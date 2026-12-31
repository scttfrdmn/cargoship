//go:build integration

package cmd

import (
	"bytes"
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
// One that records no bucket was written to none. Now the undo is stored
// here, as the compaction is, and the other bucket is left as it was.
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
		{"a manifest that records another bucket is stored here, not there", "undo-2090-elsewhere", elsewhere},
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
			err = undoIfAncestorChanged(ctx, &warn, e.s3, e.bucket, tc.prefix, sent.Key+preCompactBackupSuffix, "u-tgt", "run-1",
				[]*manifest.Manifest{ancestor}, reads, &sent, original, &compacted, nil, manifest.StoredSSE{}, manifest.StoredSSE{})
			require.Error(t, err)
			if tc.recorded != "" {
				assert.Equal(t, theirs, objectsUnder2090(t, e.s3, elsewhere, tc.prefix)[key],
					"the undo was stored over the manifest in the bucket the version records")
			}
			assert.Contains(t, err.Error(), "so the compaction is undone")
			stored := e.manifestOf(t, tc.prefix, "u-tgt")
			assert.Equal(t, "u-anc", stored.PreviousManifestID, "the undo is stored here")
			assert.Equal(t, e.bucket, stored.Bucket, "and records this bucket")
		})
	}
}

// TestUndoIfAncestorChanged_StoresACopiedDatasetsBackupByteForByte pins the
// #2096 review's L1. The undo of a compaction stores its backup's bytes
// (#2062). A version copied or replicated here from another bucket records
// that one, and so does its backup, a copy of the object prune read: the
// undo set the manifest to record this bucket first, as #2090 has the write
// go here, so the backup was never the manifest's bytes, and the undo always
// stored the re-encoding, of another size than the backup, which a writer
// that can't read its manifests may take for the compaction (#2057). Now
// the backup is stored here byte for byte, and nothing in the other bucket.
func TestUndoIfAncestorChanged_StoresACopiedDatasetsBackupByteForByte(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	elsewhere := e.bucket + "-recorded"
	_, err := e.s3.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(elsewhere)})
	require.NoError(t, err)
	dropBucketAtCleanup(t, e.s3, elsewhere)
	const prefix = "undo-2096-copied-bytes"
	ancestor := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "u-anc", Bucket: e.bucket, Prefix: prefix}
	require.NoError(t, ancestor.UploadToS3(ctx, e.s3, true))
	// The copy of the version, here: the original's bytes, which record the
	// bucket it was copied from.
	target := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "u-tgt", Bucket: elsewhere,
		Prefix: prefix, PreviousManifestID: "u-anc", SourcePath: "/cargoship-test-2096/copied"}
	key := manifest.UploadKey(prefix, "u-tgt", manifest.ManifestFileNameGZ)
	body, err := target.ToJSONCompressed()
	require.NoError(t, err)
	e.putObject(t, key, string(body))
	original, err := target.ToJSON()
	require.NoError(t, err)
	// Its backup, a copy of the object prune read, as storeCompactionBackup
	// stores it, and the compaction over it.
	bakKey := key + preCompactBackupSuffix
	_, err = e.s3.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(bakKey),
		CopySource: aws.String(e.bucket + "/" + key)})
	require.NoError(t, err)
	backup := e.object(t, bakKey)
	compacted := *target
	compacted.Bucket, compacted.PreviousManifestID = e.bucket, ""
	var sent manifest.SentObject
	require.NoError(t, compacted.UploadToS3(ctx, e.s3, true, manifest.RecordSent(&sent)))
	// The ancestor reads as rewritten since: its ETag isn't the one read.
	reads := map[string]manifest.ManifestSource{"u-anc": {Bucket: e.bucket,
		Key: manifest.UploadKey(prefix, "u-anc", manifest.ManifestFileNameGZ), ETag: `"0123456789abcdef0123456789abcdef"`}}
	var warn strings.Builder
	err = undoIfAncestorChanged(ctx, &warn, e.s3, e.bucket, prefix, bakKey, "u-tgt", "run-1", []*manifest.Manifest{ancestor}, reads,
		&sent, original, &compacted, nil, manifest.StoredSSE{}, manifest.StoredSSE{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "so the compaction is undone")

	stored := e.object(t, key)
	assert.True(t, bytes.Equal(backup, stored), "the undo is the backup, byte for byte: %d bytes, the backup %d",
		len(stored), len(backup))
	assert.NotContains(t, warn.String(), "falls back to storing the re-encoding")
	assert.Empty(t, objectsUnder2090(t, e.s3, elsewhere, prefix), "nothing is written in the bucket the copy records")
}
