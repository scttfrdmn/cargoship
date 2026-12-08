package cmd

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	versionpkg "github.com/scttfrdmn/cargoship/internal/version"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// recordPending records m, the version whose manifest write u couldn't
// confirm, beside p's manifest cache entry (#1952), for a cycle whose
// previous version came from source. A writer whose role can't read its
// manifests had its read-back of the write denied, so the cycle left its
// entry on the version before, and the next one built on that again: a
// second version of the same change, parented as the first, after the
// pipeline uploaded every changed file again. The next cycle lists u's key
// instead (settlePendingVersion). A cycle that read S3 records nothing: the
// next one sees the version there. It returns what the cycle's failure says
// of it, "" when nothing is recorded.
func recordPending(p syncRunParams, source string, m *manifest.Manifest, u *pipeline.ManifestUnconfirmedError) string {
	if p.manifestCache == nil || source == deltaSourceS3 || m == nil || u == nil || u.Sent.Key == "" {
		return ""
	}
	base, err := pendingBase(p)
	if err == nil {
		err = p.manifestCache.SavePending(cacheKeyFor(p),
			manifestcache.Pending{Base: base, Sent: u.Sent, KMS: p.enc.kmsKeyID != ""}, m)
	}
	if err != nil {
		return fmt.Sprintf("this writer couldn't record upload %s as a version to look for (%v), so if its manifest is "+
			"stored, the next cycle stores its changes again, as a second version", m.UploadID, err)
	}
	return fmt.Sprintf("this writer can't read its manifests, so the next cycle lists s3://%s/%s: if the manifest this "+
		"cycle sent is there, it builds on upload %s, and if nothing is, it stores the changes again",
		p.bucket, u.Sent.Key, m.UploadID)
}

// pendingBase is the upload ID of p's manifest cache entry, of any age, or
// "" when there is none: what a pending version is settled against (#1952).
func pendingBase(p syncRunParams) (string, error) {
	m, _, err := p.manifestCache.LoadExpired(cacheKeyFor(p))
	switch {
	case err == nil:
		return m.UploadID, nil
	case errors.Is(err, manifestcache.ErrNotFound):
		return "", nil
	}
	return "", err
}

// settlePendingVersion settles the version the last cycle recorded as one it
// couldn't confirm it stored (recordPending, #1952), before this cycle
// builds on prev. The record is settled only against the entry it was
// recorded beside: one saved since makes it stale. A cycle that read S3
// sees the version there, so it only drops the record. Otherwise the cycle
// lists the version's manifest key, which the writer's role may list:
//
//   - The manifest the last cycle sent, by its size and ETag (any ETag,
//     under a KMS key): the version is stored. It is saved as the entry, on
//     the entry it builds on, as that cycle would have saved it, and the
//     cycle builds on it. Its local resume state goes: nothing resumes it.
//   - Nothing: the write didn't land, so the cycle stores the changes again.
//   - Another object: it isn't trusted, and the cycle builds on the entry, as
//     before, which leaves the dataset with both versions.
//   - A listing that S3 denies: the record stays, and the cycle builds on the
//     entry, as before.
//
// The last two, and a version the cycle can't record as its entry, return
// warning, which a cycle with changes puts in its heartbeat: it stores a
// second version of the change, if the first is stored. The rest are said in
// the resolution's note. Any other failure to list fails the cycle, as a
// failure to list the cached version does (checkCachedParent).
func settlePendingVersion(ctx context.Context, p syncRunParams, prev previousManifestResolution) (
	_ previousManifestResolution, warning string, _ error) {
	if p.manifestCache == nil || p.force {
		return prev, "", nil
	}
	k := cacheKeyFor(p)
	pend, m, ok, err := p.manifestCache.LoadPending(k)
	if err != nil {
		return prev, fmt.Sprintf("%v. Remove it: until then, a version a cycle couldn't confirm it stored isn't looked "+
			"for, and if one is stored, the next version with its changes is a second one", err), nil
	}
	if !ok {
		return prev, "", nil
	}
	// drop removes the record, with note for the resolution and warning to return.
	drop := func(note, warning string) (previousManifestResolution, string, error) {
		if err := p.manifestCache.RemovePending(k); err != nil {
			note = joinWarnings(note, err.Error())
		}
		prev.note = joinWarnings(prev.note, note)
		return prev, warning, nil
	}
	if base, err := pendingBase(p); prev.source == deltaSourceS3 || err != nil || base != pend.Base {
		return drop("", "")
	}
	what := fmt.Sprintf("upload %s, the version the last cycle couldn't confirm it stored,", m.UploadID)
	second := "so this cycle builds on the version before it, and if it has changes, the dataset gets a second version of them"
	listed, found, err := listedStamp(ctx, p.s3Client, p.bucket, pend.Sent.Key)
	switch {
	case isAccessDenied(err):
		return prev, fmt.Sprintf("%s can't be looked for: listing s3://%s/%s was denied (%v), %s", what, p.bucket,
			pend.Sent.Key, err, second), nil
	case err != nil:
		return prev, "", fmt.Errorf("list s3://%s/%s, the manifest of %s: %w", p.bucket, pend.Sent.Key, what, err)
	case !found:
		return drop(fmt.Sprintf("%s isn't stored: nothing is at s3://%s/%s, so this cycle stores its changes again", what,
			p.bucket, pend.Sent.Key), "")
	case !pend.Stored(listed):
		return drop("", fmt.Sprintf("%s isn't built on: the object at s3://%s/%s (%d bytes, ETag %s) isn't the manifest "+
			"that cycle sent (%d bytes, ETag %s), and this writer can't read it, %s", what, p.bucket, pend.Sent.Key,
			listed.Size, listed.ETag, pend.Sent.Size, pend.Sent.ETag, second))
	}
	effective := m
	if m.PreviousManifestID != "" {
		base, _, err := p.manifestCache.LoadExpired(k)
		if err != nil || base.UploadID != m.PreviousManifestID {
			return drop("", fmt.Sprintf("%s is stored, but it doesn't build on the version this writer's manifest cache "+
				"records, %s", what, second))
		}
		effective = manifest.MergeChain([]*manifest.Manifest{m, base})
	}
	if err := p.manifestCache.Save(k, effective, versionpkg.Version, manifestcache.WithStamp(listed)); err != nil {
		return prev, fmt.Sprintf("%s is stored, but this writer couldn't record it in its manifest cache (%v), %s", what,
			err, second), nil
	}
	note := fmt.Sprintf("%s is: S3 lists the manifest it sent at s3://%s/%s, so this cycle builds on it", what, p.bucket,
		pend.Sent.Key)
	if err := p.manifestCache.RemovePending(k); err != nil {
		note = joinWarnings(note, err.Error())
	}
	if err := resume.DeleteState(m.UploadID); err != nil {
		note = joinWarnings(note, fmt.Sprintf("its local resume state couldn't be removed (%v), but it is stored, so "+
			"don't resume it", err))
	}
	pm, err := p.manifestCache.Load(k, p.manifestCacheMaxAge)
	if err != nil {
		return prev, "", fmt.Errorf("read the manifest cache entry this cycle saved for %s: %w", what, err)
	}
	return previousManifestResolution{manifest: pm, source: deltaSourceCache, note: joinWarnings(prev.note, note)}, "", nil
}

// listedStamp returns the object a listing finds at key, as an
// ObjectStamp, with found false when none is there.
func listedStamp(ctx context.Context, client s3ListObjectsAPI, bucket, key string) (manifest.ObjectStamp, bool, error) {
	out, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(key),
		MaxKeys: aws.Int32(1)})
	if err != nil {
		return manifest.ObjectStamp{}, false, err
	}
	if len(out.Contents) == 0 || aws.ToString(out.Contents[0].Key) != key {
		return manifest.ObjectStamp{}, false, nil
	}
	o := out.Contents[0]
	return manifest.ObjectStamp{Key: key, Size: aws.ToInt64(o.Size), ETag: aws.ToString(o.ETag)}, true, nil
}
