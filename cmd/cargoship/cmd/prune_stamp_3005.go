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

// unstampable is why prune can't store a kept version's manifest again:
// why, as the refusal says it, and then, what lets a later prune do it, or
// "".
type unstampable struct {
	why, then string
}

func (u *unstampable) Error() string { return u.why }

// stampable returns how upload id's manifest, which prune read as src, is
// stored, by a HEAD of it, which a stamp stores it as again
// (manifestStoredAs), or why prune can't store it again (unstampable). It is
// checked before prune writes anything, in a dry run too, and again just
// before the stamp is stored.
//
//   - It must be at the key a stamp stores (manifest.json.gz at the
//     normalized key, which every release since v0.44.0 writes, #1012): one
//     read from another key would be left there beside the stamp.
//   - It must be the object prune listed: another command stored it again
//     since, and the stamp would replace what that command stored.
//   - It must be under no Object Lock legal hold or retention: the bucket
//     keeps that object as it is, and prune doesn't store another manifest
//     over one the operator locked, though S3 would keep the locked one as an
//     earlier version.
func stampable(ctx context.Context, s3Client *s3.Client, bucket, prefix, id string, src manifest.ManifestSource,
	now time.Time) (manifest.StoredSSE, error) {
	key := manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)
	if src.Key != "" && src.Key != key {
		return manifest.StoredSSE{}, &unstampable{why: fmt.Sprintf("its manifest was read from s3://%s/%s, not from "+
			"s3://%s/%s, where prune stores a manifest, and a stamp stored there would leave the one read beside it",
			bucket, src.Key, bucket, key)}
	}
	head, err := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		return manifest.StoredSSE{}, fmt.Errorf("read how its manifest s3://%s/%s is stored: %w", bucket, key, err)
	}
	if src.ETag != "" && aws.ToString(head.ETag) != src.ETag {
		return manifest.StoredSSE{}, &unstampable{why: fmt.Sprintf("its manifest s3://%s/%s isn't the one prune "+
			"checked (ETag %s when listed, %s now): another command, such as balance, stored it again meanwhile",
			bucket, key, src.ETag, aws.ToString(head.ETag)), then: "run prune again to plan against the versions as they are now"}
	}
	if head.ObjectLockLegalHoldStatus == types.ObjectLockLegalHoldStatusOn {
		return manifest.StoredSSE{}, &unstampable{why: fmt.Sprintf("its manifest s3://%s/%s is under an Object Lock "+
			"legal hold, so prune doesn't store another manifest over it", bucket, key),
			then: "run prune again once the legal hold is removed"}
	}
	if head.ObjectLockMode != "" && head.ObjectLockRetainUntilDate != nil && head.ObjectLockRetainUntilDate.After(now) {
		until := head.ObjectLockRetainUntilDate.UTC().Format(time.RFC3339)
		return manifest.StoredSSE{}, &unstampable{why: fmt.Sprintf("its manifest s3://%s/%s is under Object Lock "+
			"retention (%s mode) until %s, so prune doesn't store another manifest over it", bucket, key,
			head.ObjectLockMode, until), then: "run prune again once the retention ends, at " + until}
	}
	sse := manifest.StoredSSEOf(head)
	if head.ServerSideEncryption == types.ServerSideEncryptionAes256 {
		sse.Algorithm = types.ServerSideEncryptionAes256 // as manifestStoredAs keeps it
	}
	return sse, nil
}

// checkStamps returns the refusal of a prune of dataset datasetID under
// prefix, of plan, made from members, the dataset's versions, as listed
// (listed, by upload ID), when it can't store one of the kept versions it
// stamps (plan.StampIDs, stampable), before it writes anything, in a dry
// run too.
func checkStamps(ctx context.Context, s3Client *s3.Client, bucket, prefix, datasetID string, plan *manifest.PrunePlan,
	members []*manifest.Manifest, listed map[string]manifest.ManifestSource) error {
	for _, id := range plan.StampIDs {
		if _, err := stampable(ctx, s3Client, bucket, prefix, id, listed[id], time.Now()); err != nil {
			return stampRefusal(datasetID, id, plan, members, "refusing to prune", "so nothing was changed", nil, err)
		}
	}
	return nil
}

// stampVersion stores kept version id's manifest under prefix in bucket
// again, recording that a read by date counts it from at
// (manifest.Manifest.NotBefore), as prune listed it (listed, by upload ID),
// and stored as it is. stamped is false when it records that time, or a
// later one, already: another prune stamped it meanwhile. warn gets the
// warnings.
//
// The stamp only adds a time later than the version records. It is stored
// on condition that the manifest is still the one read (manifest.IfUnchanged),
// as a compaction is, and read back.
func stampVersion(ctx context.Context, warn io.Writer, s3Client *s3.Client, bucket, prefix, id string, at time.Time,
	listed map[string]manifest.ManifestSource) (stamped bool, err error) {
	m, src, err := manifest.DownloadFromS3WithOptions(ctx, s3Client, nil, bucket, prefix, id,
		manifest.DownloadOptions{ETag: true})
	if err != nil {
		return false, fmt.Errorf("read its manifest: %w", err)
	}
	if was, ok := listed[id]; ok && (was.Key != src.Key || was.ETag != "" && src.ETag != "" && was.ETag != src.ETag) {
		return false, &unstampable{why: fmt.Sprintf("its manifest isn't the one prune checked (listed at %s with ETag "+
			"%s, read at %s with ETag %s): another command, such as balance, stored it again meanwhile", was.Key,
			was.ETag, src.Key, src.ETag), then: "run prune again to plan against the versions as they are now"}
	}
	if !m.NewestCreatedAt().Before(at) {
		return false, nil
	}
	sse, err := stampable(ctx, s3Client, bucket, prefix, id, src, time.Now())
	if err != nil {
		return false, err
	}
	// The bucket prune stores in, as a compaction records it (#2090): a
	// dataset copied from another bucket records that one.
	m.Bucket = bucket
	m.NotBefore = at.UTC()
	if !src.GuardsWriteOf(m, false) {
		_, _ = fmt.Fprintf(warn, "Warning: S3 gave no ETag for the manifest of %s, so storing it again can't check that "+
			"no other command, such as balance, changed it meanwhile\n", id)
	}
	if err := m.UploadToS3(ctx, s3Client, true, manifest.IfUnchanged(src), manifest.StoredUnder(sse)); err != nil {
		if errors.Is(err, manifest.ErrManifestChanged) {
			return false, &unstampable{why: fmt.Sprintf("its manifest changed while prune stored it again (another "+
				"command, such as balance, stored it), so nothing of the stamp is stored: %v", err),
				then: "run prune again to plan against the versions as they are now"}
		}
		return false, &unstampable{why: fmt.Sprintf("storing its manifest again failed: %v", err),
			then: "run prune again once what stopped the write is fixed (it needs s3:PutObject on s3://" + bucket + "/" +
				manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ) + ")"}
	}
	check, err := manifest.DownloadFromS3(ctx, s3Client, bucket, prefix, id)
	if err != nil {
		return false, fmt.Errorf("read its manifest back once stored again: %w", err)
	}
	if check.NewestCreatedAt().Before(at) {
		return false, &unstampable{why: "its manifest, read back once stored again, doesn't record the time: another " +
			"command, such as balance, stored it again meanwhile", then: "run prune again to plan against the versions as they are now"}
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
