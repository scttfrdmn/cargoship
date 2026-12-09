//go:build integration

package cmd

import (
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestUndoIfAncestorChanged_StoresTheUndoInThePrunedBucket pins #2090 at the
// undo. The undo of a compaction stores the version's manifest as prune read
// it, and the write went to the bucket that manifest records. One copied from
// another bucket records that one, so the undo was a plain write over the
// original's manifest there, and the compaction, which may name objects the
// command that rewrote the version deleted, was kept here, said to be undone.
// Now the write's condition can't apply, and the undo fails before anything
// is sent. A manifest that records no bucket is stored here, as it was read.
func TestUndoIfAncestorChanged_StoresTheUndoInThePrunedBucket(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	elsewhere := e.bucket + "-recorded"
	_, err := e.s3.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(elsewhere)})
	require.NoError(t, err)
	dropBucketAtCleanup(t, e.s3, elsewhere)
	for _, tc := range []struct {
		name, prefix string
		// recorded is the bucket the version's manifest records.
		recorded string
	}{
		{"a manifest that records another bucket isn't stored there", "undo-2090-elsewhere", elsewhere},
		{"a manifest that records no bucket is stored here", "undo-2090-none", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ancestor := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "u-anc", Bucket: e.bucket, Prefix: tc.prefix}
			require.NoError(t, ancestor.UploadToS3(ctx, e.s3, true))
			target := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "u-tgt", Bucket: tc.recorded,
				Prefix: tc.prefix, PreviousManifestID: "u-anc", SourcePath: "/cargoship-test-2090/as-read"}
			original, err := target.ToJSON()
			require.NoError(t, err)
			key := manifest.UploadKey(tc.prefix, "u-tgt", manifest.ManifestFileNameGZ)
			var theirs string
			if tc.recorded != "" {
				// The original's manifest, in the bucket the copy records.
				orig := *target
				orig.SourcePath = "/cargoship-test-2090/the-original"
				require.NoError(t, orig.UploadToS3(ctx, e.s3, true))
				theirs = objectsUnder2090(t, e.s3, elsewhere, tc.prefix)[key]
				require.NotEmpty(t, theirs)
			}
			compacted := *target
			compacted.Bucket, compacted.PreviousManifestID = e.bucket, ""
			var sent manifest.SentObject
			require.NoError(t, compacted.UploadToS3(ctx, e.s3, true, manifest.RecordSent(&sent)))
			// The ancestor reads as rewritten since: its ETag isn't the one read.
			reads := map[string]manifest.ManifestSource{"u-anc": {Bucket: e.bucket,
				Key: manifest.UploadKey(tc.prefix, "u-anc", manifest.ManifestFileNameGZ), ETag: `"0123456789abcdef0123456789abcdef"`}}
			var warn strings.Builder
			err = undoIfAncestorChanged(ctx, &warn, e.s3, e.bucket, tc.prefix, sent.Key+preCompactBackupSuffix, "u-tgt",
				[]*manifest.Manifest{ancestor}, reads, &sent, original, &compacted, nil)
			require.Error(t, err)
			stored := e.manifestOf(t, tc.prefix, "u-tgt")
			if tc.recorded == "" {
				assert.Contains(t, err.Error(), "so the compaction is undone")
				assert.Equal(t, "u-anc", stored.PreviousManifestID, "the undo is stored here")
				return
			}
			assert.Equal(t, theirs, objectsUnder2090(t, e.s3, elsewhere, tc.prefix)[key],
				"the undo was stored over the manifest in the bucket the version records")
			assert.NotContains(t, err.Error(), "so the compaction is undone")
			assert.Contains(t, err.Error(), "undoing the compaction failed")
			assert.ErrorIs(t, err, manifest.ErrConditionNotApplicable)
			assert.Empty(t, stored.PreviousManifestID, "the compaction stays, and the error says so")
		})
	}
}
