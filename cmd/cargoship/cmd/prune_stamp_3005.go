package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// A prune's stamps (#3005). A read by date (restore --as-of, browse --as-of,
// dataset diff with a date) counts a version from the newest time of it and
// the versions it continues (manifest.EffectiveTimes): a full version counts
// from the version it records it replaced (#2886). Once a prune removed that
// version, the full version counted from its own time, which a writer whose
// clock was behind recorded, and a date before the version it replaced took
// it again. So a prune stores such a kept version again, recording the time
// it counted from (manifest.Manifest.NotBefore), after its compactions and
// before it deletes anything (manifest.PrunePlan.StampIDs).

// unstampable is why prune, or delete (#3053), can't store a version's
// manifest again: why, as the refusal says it, and then, what lets a later
// run do it, or "".
type unstampable struct {
	why, then string
}

func (u *unstampable) Error() string { return u.why }

// runAgain is what lets by, the command storing a stamp, store it once
// another command changed a manifest it checked: running it again.
func runAgain(by string) string {
	if by == "prune" {
		return "run prune again to plan against the versions as they are now"
	}
	return "run " + by + " again, which checks the versions as they are now"
}

// stampable returns how upload id's manifest, which by, the command storing
// the stamp ("prune", or "delete" since #3053), read as src, is stored, by a
// HEAD of it, which a stamp stores it as again (manifestStoredAs), or why by
// can't store it again (unstampable). It is checked before by writes
// anything, in a dry run too, and again just before the stamp is stored.
//
//   - It must be at the key a stamp stores (manifest.json.gz at the
//     normalized key, which every release since v0.44.0 writes, #1012): one
//     read from another key would be left there beside the stamp.
//   - It must have been read with its ETag, which the stamp is stored on
//     condition of (manifest.IfUnchanged), and which tells whether it is
//     the object by listed (#3150). With none, the stamp was a plain write,
//     of which by warned, over what another command stored meanwhile.
//   - It must be the object by listed: another command stored it again
//     since, and the stamp would replace what that command stored.
//
// Object Lock doesn't stop it, as it doesn't stop a compaction (the #3035
// review): a legal hold or retention keeps each stored version of the object
// as it is, and a write stores a new one, since an Object Lock bucket is
// versioned. Prune refused a stamp under either, though it compacted such a
// manifest, and v0.56.0 pruned such a dataset. A write that S3 refuses all
// the same fails, before any delete.
func stampable(ctx context.Context, by string, s3Client *s3.Client, bucket, prefix, id string,
	src manifest.ManifestSource) (manifest.StoredSSE, error) {
	key := manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)
	if src.Key != "" && src.Key != key {
		return manifest.StoredSSE{}, &unstampable{why: fmt.Sprintf("its manifest was read from s3://%s/%s, not from "+
			"s3://%s/%s, where %s stores a manifest, and a stamp stored there would leave the one read beside it",
			bucket, src.Key, bucket, key, by)}
	}
	if !manifest.ETagGiven(src.ETag) {
		return manifest.StoredSSE{}, &unstampable{why: fmt.Sprintf("the store gave no ETag for its manifest s3://%s/%s "+
			"when %s read it, so a stamp can't be stored on condition that it is still the manifest read. S3 gives an "+
			"ETag for every read; an endpoint in front of it that drops the ETag header, as a proxy or an "+
			"S3-compatible store may, has to pass it on", bucket, key, by)}
	}
	head, err := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		return manifest.StoredSSE{}, fmt.Errorf("read how its manifest s3://%s/%s is stored: %w", bucket, key, err)
	}
	if !manifest.SameETag(aws.ToString(head.ETag), src.ETag) {
		return manifest.StoredSSE{}, &unstampable{why: fmt.Sprintf("its manifest s3://%s/%s isn't the one %s "+
			"checked (ETag %s when listed, %s now): another command, such as balance, stored it again meanwhile",
			bucket, key, by, src.ETag, aws.ToString(head.ETag)), then: runAgain(by)}
	}
	sse := manifest.StoredSSEOf(head)
	if head.ServerSideEncryption == types.ServerSideEncryptionAes256 {
		sse.Algorithm = types.ServerSideEncryptionAes256 // as manifestStoredAs keeps it
	}
	return sse, nil
}

// checkPruneRewrites returns the refusal of a prune of dataset datasetID under
// prefix, of plan, made from members, the dataset's versions, as listed
// (listed, by upload ID), when it can't store one of the kept versions it
// compacts (plan.CompactIDs, compactionUnguarded, #3150) or stamps
// (plan.StampIDs, stampable), or can't tell is unchanged before it deletes
// (keptListedWithNoETag), before it writes anything, in a dry run too.
func checkPruneRewrites(ctx context.Context, s3Client *s3.Client, bucket, prefix, datasetID string, plan *manifest.PrunePlan,
	members []*manifest.Manifest, listed map[string]manifest.ManifestSource) error {
	fetch := inMemoryFetch(members)
	for _, id := range plan.CompactIDs {
		target, err := fetch(ctx, id)
		var chain []*manifest.Manifest
		if err == nil {
			chain, err = manifest.ResolveChain(ctx, target, fetch)
		}
		if err == nil {
			err = compactionUnguarded(chain, listed, bucket, prefix)
		}
		if err != nil {
			return fmt.Errorf("refusing to prune dataset %s, so nothing was changed: %w", datasetID, err)
		}
	}
	for _, id := range plan.StampIDs {
		if _, err := stampable(ctx, "prune", s3Client, bucket, prefix, id, listed[id]); err != nil {
			return stampRefusal(datasetID, id, plan, members, "refusing to prune", "so nothing was changed", nil, err)
		}
	}
	// The #3184 review, round 2, 2: and a kept version that --execute's
	// check before the deletes (keptChainsRefusal) refuses, as it was listed
	// with no ETag. A dry run exited 0 for a prune --execute refused.
	return keptListedWithNoETag(plan.Keep, listed, bucket)
}

// stampVersion stores kept version id's manifest under prefix in bucket
// again, recording that a read by date counts it from at
// (manifest.Manifest.NotBefore), as by, the command storing it ("prune", or
// "delete" since #3053), listed it (listed, by upload ID, or, when listed is
// nil, as it is read now), and stored as it is. stamped is false when it
// records that time, or a later one, already: another prune or delete
// stamped it meanwhile. warn gets the warnings.
//
// The stamp only adds a time later than the version records. It is stored
// on condition that the manifest is still the one read (manifest.IfUnchanged),
// as a compaction is, and read back. It is the JSON as stored with
// not_before set, every other byte kept (manifest.StoreNotBefore, the #3035
// review): a field a later release recorded is kept, and so is the bucket
// and prefix the manifest records, while it is stored at the key it was read
// from, under prefix in bucket.
func stampVersion(ctx context.Context, by string, warn io.Writer, s3Client *s3.Client, bucket, prefix, id string,
	at time.Time, listed map[string]manifest.ManifestSource) (stamped bool, err error) {
	m, src, err := manifest.DownloadFromS3WithOptions(ctx, s3Client, nil, bucket, prefix, id,
		manifest.DownloadOptions{ETag: true})
	if err != nil {
		return false, fmt.Errorf("read its manifest: %w", err)
	}
	if was, ok := listed[id]; ok && !manifest.ETagGiven(was.ETag) {
		// The #3184 review, round 2, 1: two reads are of one object only by
		// ETags given and equal. With none for the listing, it was taken for
		// the one read.
		return false, &unstampable{why: fmt.Sprintf("the store gave no ETag for its manifest s3://%s/%s when %s "+
			"listed it, so whether the manifest read now is the one %s checked can't be told", bucket, was.Key, by, by)}
	}
	if was, ok := listed[id]; ok && (was.Key != src.Key ||
		manifest.ETagGiven(src.ETag) && !manifest.SameETag(was.ETag, src.ETag)) {
		return false, &unstampable{why: fmt.Sprintf("its manifest isn't the one %s checked (listed at %s with ETag "+
			"%s, read at %s with ETag %s): another command, such as balance, stored it again meanwhile", by, was.Key,
			was.ETag, src.Key, src.ETag), then: runAgain(by)}
	}
	if !m.NewestCreatedAt().Before(at) {
		return false, nil
	}
	sse, err := stampable(ctx, by, s3Client, bucket, prefix, id, src)
	if err != nil {
		return false, err
	}
	_, err = manifest.StoreNotBefore(ctx, s3Client, bucket, prefix, id, src, at, manifest.IfUnchanged(src),
		manifest.StoredUnder(sse))
	if err != nil {
		if errors.Is(err, manifest.ErrNotPatched) {
			return false, &unstampable{why: fmt.Sprintf("its manifest can't be stored again with only the time "+
				"changed, so nothing of the stamp is stored: %v", err)}
		}
		if errors.Is(err, manifest.ErrManifestChanged) {
			return false, &unstampable{why: fmt.Sprintf("its manifest changed while %s stored it again (another "+
				"command, such as balance, stored it), so nothing of the stamp is stored: %v", by, err),
				then: runAgain(by)}
		}
		return false, &unstampable{why: fmt.Sprintf("storing its manifest again failed: %v", err),
			then: "run " + by + " again once what stopped the write is fixed (it needs s3:PutObject on s3://" + bucket + "/" +
				manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ) + ")"}
	}
	check, err := manifest.DownloadFromS3(ctx, s3Client, bucket, prefix, id)
	if err != nil {
		return false, fmt.Errorf("read its manifest back once stored again: %w", err)
	}
	if check.NewestCreatedAt().Before(at) {
		return false, &unstampable{why: "its manifest, read back once stored again, doesn't record the time: another " +
			"command, such as balance, stored it again meanwhile", then: runAgain(by)}
	}
	return true, nil
}

// stampRefusal is the error of a prune of dataset datasetID, of plan, made
// from members, that can't stamp kept version id (cause): refusing, how its
// message starts, and changed, what it says of what is stored ("so nothing
// was changed"). done are the uploads this run compacted or stamped before
// it, in order, which stand.
func stampRefusal(datasetID, id string, plan *manifest.PrunePlan, members []*manifest.Manifest, refusing, changed string,
	done []string, cause error) error {
	var k, cont *manifest.Manifest
	for _, m := range members {
		if m.UploadID == id {
			k = m
		}
	}
	if k == nil {
		return fmt.Errorf("%s dataset %s, %s: kept version %s can't be stored again with the time --as-of counts "+
			"it from (#3005): %w", refusing, datasetID, changed, id, cause)
	}
	contID := manifest.ContinuesID(k)
	for _, m := range members {
		if m.UploadID == contID {
			cont = m
		}
	}
	what := "the version it continues, upload " + contID
	if cont != nil {
		what = fmt.Sprintf("version %d (upload %s), which it continues", cont.VersionOrdinal, contID)
	}
	if k.PreviousManifestID == "" && contID == k.ReplacesManifestID {
		what = strings.Replace(what, "which it continues", "which it records it replaced", 1)
	}
	var stood string
	if len(done) > 0 {
		stood = fmt.Sprintf(" What prune stored before it stands: %s, each a valid version, and a prune again finds it "+
			"done.", strings.Join(done, ", "))
	}
	advice := ""
	if keep := manifest.KeepLastKeeping(members, contID); keep > 0 {
		advice = fmt.Sprintf(" To prune now, run prune with --keep-last %d, which keeps upload %s too, so version %d "+
			"needs no stamp.", keep, contID, k.VersionOrdinal)
	}
	var u *unstampable
	if errors.As(cause, &u) && u.then != "" {
		advice += " Or " + u.then + "."
	}
	return fmt.Errorf("%s dataset %s, %s: restore --as-of, browse --as-of and dataset diff with a date count kept "+
		"version %d (upload %s) from %s, the time of %s, which this prune removes. So prune stores its manifest "+
		"again recording that time (not_before): without it, they would count the version from its own time, %s, "+
		"and take it for a date before that one (#3005). Prune can't store it: %w.%s%s", refusing, datasetID,
		changed, k.VersionOrdinal, id, plan.NotBefore[id].UTC().Format(time.RFC3339), what,
		k.CreatedAt.UTC().Format(time.RFC3339), cause, stood, advice)
}
