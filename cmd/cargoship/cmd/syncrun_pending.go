package cmd

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go/middleware"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/s3list"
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
// next one sees the version there.
//
// The record's KMS is set when the manifest's ETag may not be the MD5 of its
// bytes (#1952 review G3): the writer's config names a KMS key, or S3
// reported SSE-KMS on a write of this cycle (reports), or of the cycle that
// stored the entry, as for a bucket whose default encryption is SSE-KMS. It
// returns what the cycle's failure says of it, "" when nothing is recorded.
func recordPending(p syncRunParams, source string, m *manifest.Manifest, u *pipeline.ManifestUnconfirmedError,
	reports *kmsReports) string {
	if p.manifestCache == nil || source == deltaSourceS3 || m == nil || u == nil || u.Sent.Key == "" {
		return ""
	}
	base, err := pendingBase(p)
	if err == nil {
		err = p.manifestCache.SavePending(cacheKeyFor(p), manifestcache.Pending{Base: base.id, Sent: u.Sent,
			KMS: p.enc.kmsKeyID != "" || reports.reported() || base.kms}, m)
	}
	if err != nil {
		return fmt.Sprintf("this writer couldn't record upload %s as a version to look for (%v), so if its manifest is "+
			"stored, the next cycle stores its changes again, as a second version", m.UploadID, err)
	}
	return fmt.Sprintf("this writer can't read its manifests, so the next cycle lists s3://%s/%s: if the manifest this "+
		"cycle sent is there, it builds on upload %s, and if nothing is, it stores the changes again",
		p.bucket, u.Sent.Key, m.UploadID)
}

// mayLandNotes records what a cycle of upload id, whose final manifest's
// write u it couldn't confirm, leaves for the next cycle and the agent: the
// version m to look for (recordPending), and when the cycle ended
// (markMayLand). It returns what the cycle's failure says of them.
func mayLandNotes(p syncRunParams, source string, m *manifest.Manifest, u *pipeline.ManifestUnconfirmedError,
	reports *kmsReports, id string) string {
	note, mark := recordPending(p, source, m, u, reports), markMayLand(id)
	if note == "" || mark == "" {
		return note + mark
	}
	return note + "; " + mark
}

// markMayLand records in the state of upload id, a cycle that ended with
// its final manifest's write one S3 may yet store, that it ended now
// (resume.MarkManifestMayLand, the #3177 review, round 2, 6). The agent
// times its retirement of the state, and its record of the upload as
// unfinished, from then, as the cycle's error says, and not only from the
// state's last save, which comes before the write. It returns what the
// cycle's failure says of it: "" when it is recorded, or there is no state,
// which leaves nothing to retire.
func markMayLand(id string) string {
	err := resume.MarkManifestMayLand(id, time.Now())
	if err == nil || errors.Is(err, resume.ErrStateNotFound) {
		return ""
	}
	return fmt.Sprintf("this cycle's resume state couldn't record when it ended (%v), so the agent times its "+
		"retirement from the state's last save, which comes before the manifest's write", err)
}

// pendingEntry is p's manifest cache entry as a pending version is recorded
// beside it and settled against (#1952): its upload ID, "" when there is
// none, and whether S3 reported SSE-KMS on the writes that stored it.
type pendingEntry struct {
	id  string
	kms bool
}

// pendingBase is p's manifest cache entry, of any age (#1952).
func pendingBase(p syncRunParams) (pendingEntry, error) {
	m, rec, err := p.manifestCache.LoadExpired(cacheKeyFor(p))
	switch {
	case err == nil:
		return pendingEntry{id: m.UploadID, kms: rec.KMS}, nil
	case errors.Is(err, manifestcache.ErrNotFound):
		return pendingEntry{}, nil
	}
	return pendingEntry{}, err
}

// kmsReports records whether S3 reported SSE-KMS, aws:kms or aws:kms:dsse,
// on a write of a cycle's (#1952 review G3). A bucket whose default
// encryption is SSE-KMS gives every object it stores so an ETag that isn't
// the MD5 of its bytes, though the writer's config names no KMS key. A
// write-only writer that lists the manifest its cycle couldn't confirm it
// stored compares the ETag only when no write reported it.
type kmsReports struct{ seen atomic.Bool }

// observe returns c, with each response to a write it makes reported to r.
// A nil c returns nil.
func (r *kmsReports) observe(c *s3.Client) *s3.Client {
	if c == nil {
		return nil
	}
	mw := middleware.InitializeMiddlewareFunc("CargoShipKMSReports", func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		out, md, err := next.HandleInitialize(ctx, in)
		if err == nil && reportsKMS(out.Result) {
			r.seen.Store(true)
		}
		return out, md, err
	})
	return s3.New(c.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(mw, middleware.Before)
		})
	})
}

// reported reports whether a write r observed reported SSE-KMS. A nil r
// observed none.
func (r *kmsReports) reported() bool {
	return r != nil && r.seen.Load()
}

// reportsKMS reports whether result, the output of an S3 call, is a write's
// that reports SSE-KMS.
func reportsKMS(result any) bool {
	var sse types.ServerSideEncryption
	switch o := result.(type) {
	case *s3.PutObjectOutput:
		sse = o.ServerSideEncryption
	case *s3.UploadPartOutput:
		sse = o.ServerSideEncryption
	case *s3.CreateMultipartUploadOutput:
		sse = o.ServerSideEncryption
	case *s3.CompleteMultipartUploadOutput:
		sse = o.ServerSideEncryption
	case *s3.CopyObjectOutput:
		sse = o.ServerSideEncryption
	}
	return sse == types.ServerSideEncryptionAwsKms || sse == types.ServerSideEncryptionAwsKmsDsse
}

// pendingSettle is what a cycle found of the version the last one recorded
// as one it couldn't confirm it stored (settlePendingVersion, #1952).
type pendingSettle struct {
	// note says what the cycle did, for the agent's log at info: it builds
	// on the version, or stores its changes again.
	note string
	// warning is for the heartbeat: the cycle doesn't build on the version,
	// which may be stored, so a version it stores of the change is a second
	// one, or for a first version, of a second dataset.
	warning string
	// held is set when the record stays until a cycle stores a version with
	// warning on its result (#1952 review G2). A cycle that fails, or stores
	// nothing, warns again, and so does the next.
	held bool
}

// unreadPending is settlePendingVersion's answer when p's pending version
// can't be read, err: a warning, and the cycle goes on, and the record stays
// (#1952 review G5). #3166 review round 2: not for a record the format floor
// refuses, which fails the cycle, as refusedCacheRecords fails it first.
func unreadPending(p syncRunParams, prev previousManifestResolution, err error) (
	previousManifestResolution, pendingSettle, error) {
	if floor.Refused(err) {
		return prev, pendingSettle{}, cacheFloorRefusal(p, err)
	}
	return prev, pendingSettle{warning: fmt.Sprintf("%v. Remove it: until then, a version a cycle couldn't confirm "+
		"it stored isn't looked for, and if one is stored, the next version with its changes is a second one", err)}, nil
}

// settlePendingVersion settles the version the last cycle recorded as one it
// couldn't confirm it stored (recordPending, #1952), before this cycle
// builds on prev. The record is settled only against the entry it was
// recorded beside: one saved since makes it stale, and it is removed. One
// that can't be read keeps it (#1952 review G5). A cycle that read S3 sees
// the version there, so it only removes the record. Otherwise the cycle
// lists the version's manifest key, which the writer's role may list:
//
//   - The manifest the last cycle sent, by its size and ETag (any ETag, when
//     the record says the manifest is under a KMS key): the version is
//     stored. It is saved as the entry, on the entry it builds on, as that
//     cycle would have saved it, and the cycle builds on it. Its local
//     resume state goes: nothing resumes it. An entry that had expired is
//     saved as old as it was, and re-validated as #1757 re-validates it.
//   - Nothing: the write didn't land, so the cycle stores the changes again.
//   - Another object: it isn't trusted, and the cycle builds on the entry, as
//     before, which leaves the dataset with both versions.
//   - A listing that S3 denies: the cycle builds on the entry, as before.
//
// The last two, a stored version that doesn't build on the entry, and one
// the cycle can't record as its entry, return a warning, which the cycle's
// heartbeat carries, and the record stays until a cycle stores a version
// with it (#1952 review G2): that version is a second one of the change, if
// the first is stored. The rest are said in the settle's note. Any other
// failure to list fails the cycle, as a failure to list the cached version
// does (checkCachedParent).
func settlePendingVersion(ctx context.Context, p syncRunParams, prev previousManifestResolution) (
	previousManifestResolution, pendingSettle, error) {
	if p.manifestCache == nil || p.force {
		return prev, pendingSettle{}, nil
	}
	k := cacheKeyFor(p)
	pend, m, ok, err := p.manifestCache.LoadPending(k)
	if err != nil {
		return unreadPending(p, prev, err)
	}
	if !ok {
		return prev, pendingSettle{}, nil
	}
	// drop removes the record, with s for the settle.
	drop := func(s pendingSettle) (previousManifestResolution, pendingSettle, error) {
		if err := p.manifestCache.RemovePending(k); err != nil {
			prev.note = joinWarnings(prev.note, err.Error())
		}
		return prev, s, nil
	}
	if prev.source == deltaSourceS3 {
		return drop(pendingSettle{})
	}
	what := fmt.Sprintf("upload %s, the version the last cycle couldn't confirm it stored,", m.UploadID)
	base, err := pendingBase(p)
	switch {
	case err != nil:
		prev.note = joinWarnings(prev.note, fmt.Sprintf("%s is looked for once this writer's manifest cache entry, "+
			"which it was recorded beside, can be read", what))
		return prev, pendingSettle{}, nil
	case base.id != pend.Base:
		return drop(pendingSettle{})
	}
	second := "so this cycle builds on the version before it, and if it has changes, the dataset gets a second version of them"
	if pend.Base == "" {
		second = "so this cycle uploads a full version that doesn't build on it, and if it is stored, this watch path " +
			"has a second dataset"
	}
	held := func(warning string) (previousManifestResolution, pendingSettle, error) {
		return prev, pendingSettle{warning: warning, held: true}, nil
	}
	listed, found, err := listedStamp(ctx, p.s3Client, p.bucket, pend.Sent.Key)
	switch {
	case isAccessDenied(err):
		return held(fmt.Sprintf("%s can't be looked for: listing s3://%s/%s was denied (%v), %s", what, p.bucket,
			pend.Sent.Key, err, second))
	case err != nil:
		return prev, pendingSettle{}, fmt.Errorf("list s3://%s/%s, the manifest of %s: %w", p.bucket, pend.Sent.Key, what, err)
	case !found:
		return drop(pendingSettle{note: fmt.Sprintf("%s isn't stored: nothing is at s3://%s/%s, so this cycle stores its "+
			"changes again", what, p.bucket, pend.Sent.Key)})
	case !pend.Stored(listed.ObjectStamp):
		return held(fmt.Sprintf("%s isn't built on: the object at s3://%s/%s (%d bytes, ETag %s) isn't the manifest "+
			"that cycle sent (%d bytes, ETag %s), and this writer can't read it, %s", what, p.bucket, pend.Sent.Key,
			listed.Size, listed.ETag, pend.Sent.Size, pend.Sent.ETag, second))
	}
	effective := m
	// #3170 review, round 3, item 2: a listing's stamp, which ties the
	// entry to the store only when its ETag is that of the bytes the
	// record holds (pend.Sent), as it isn't under a KMS key.
	opts := []manifestcache.SaveOption{manifestcache.WithListedStamp(listed.ObjectStamp, pend.Sent.ETag), manifestcache.WithKMS(pend.KMS)}
	if m.PreviousManifestID != "" {
		baseM, _, err := p.manifestCache.LoadExpired(k)
		if err != nil || baseM.UploadID != m.PreviousManifestID {
			return held(fmt.Sprintf("%s is stored, but it doesn't build on the version this writer's manifest cache "+
				"records, %s", what, second))
		}
		// #2728 review round 6: as a view, as cacheEffective saves one.
		effective = manifest.MergeView([]*manifest.Manifest{m, baseM})
		opts = append(opts, manifestcache.WithListed(listed.at)) // #1861, as cacheEffective records it
	}
	if prev.expired != nil {
		opts = append(opts, manifestcache.KeepCachedAt())
	}
	if err := p.manifestCache.Save(k, effective, versionpkg.Version, opts...); err != nil {
		return held(fmt.Sprintf("%s is stored, but this writer couldn't record it in its manifest cache (%v), %s", what,
			err, second))
	}
	settled := pendingSettle{note: fmt.Sprintf("%s is: S3 lists the manifest it sent at s3://%s/%s, so this cycle builds "+
		"on it", what, p.bucket, pend.Sent.Key)}
	if m.PreviousManifestID == "" {
		// #1952 review G6: a full version builds on no earlier one, as
		// cacheEffective clears the record for one a cycle stores. #3170
		// review, round 4, rule C: and when the listing's ETag is that of
		// the bytes the record holds, which confirms the store holds them,
		// this release's own older form of the record, and a damaged one,
		// goes too (ClearRewrites).
		if err := clearRewrites(p.manifestCache, k, manifest.SameETag(listed.ETag, pend.Sent.ETag)); err != nil {
			settled.warning = rewritesNotCleared(p.manifestCache.RewritesPath(k),
				what+" a full version, was saved as the entry", err)
		}
	}
	note := ""
	if err := p.manifestCache.RemovePending(k); err != nil {
		note = err.Error()
	}
	// #3170 review, round 6: what the removal says, in the cycle's notes.
	if err := resume.DeleteStateNoting(m.UploadID, p.stateNotes.notes()); err != nil {
		note = joinWarnings(note, fmt.Sprintf("the local resume state of upload %s couldn't be removed (%v), but it is "+
			"stored, so don't resume it", m.UploadID, err))
	}
	if prev.expired != nil {
		// #1952 review: as resolvePreviousManifest resolves an expired entry,
		// for revalidateExpired to list what it names.
		xm, rec, err := p.manifestCache.LoadExpired(k)
		if err != nil {
			return prev, pendingSettle{}, fmt.Errorf("read the manifest cache entry this cycle saved for %s: %w", what, err)
		}
		return previousManifestResolution{source: deltaSourceNone, note: joinWarnings(prev.note, note), unlisted: prev.unlisted, identity: xm,
			own: true, expired: xm, expiredChain: rec.Chain, expiredStamps: rec.Stamps, recorded: rec}, settled, nil
	}
	pm, rec, err := p.manifestCache.LoadRecorded(k, p.manifestCacheMaxAge)
	if err != nil {
		return prev, pendingSettle{}, fmt.Errorf("read the manifest cache entry this cycle saved for %s: %w", what, err)
	}
	return previousManifestResolution{manifest: pm, source: deltaSourceCache, note: joinWarnings(prev.note, note),
		recorded: rec}, settled, nil
}

// listedManifest is an object a listing found: its stamp, and when S3 stored
// it.
type listedManifest struct {
	manifest.ObjectStamp
	at time.Time
}

// listedStamp returns the object a listing finds at key, with found false
// when none is there.
func listedStamp(ctx context.Context, client s3ListObjectsAPI, bucket, key string) (listedManifest, bool, error) {
	out, err := s3list.ListObjectsV2(ctx, client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(key),
		MaxKeys: aws.Int32(1)})
	if err != nil {
		return listedManifest{}, false, err
	}
	if len(out.Contents) == 0 || aws.ToString(out.Contents[0].Key) != key {
		return listedManifest{}, false, nil
	}
	o := out.Contents[0]
	return listedManifest{ObjectStamp: manifest.ObjectStamp{Key: key, Size: aws.ToInt64(o.Size), ETag: aws.ToString(o.ETag)},
		at: aws.ToTime(o.LastModified)}, true, nil
}
