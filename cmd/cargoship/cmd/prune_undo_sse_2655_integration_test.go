//go:build integration

package cmd

import (
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestUndoIfAncestorChanged_StoresTheUndoAsTheCompaction pins #2655 and the
// #2638 review's fifth point: the undo of a compaction stored the version's
// manifest again as its backup's content records, and anyone who may
// PutObject may write that content. A version of a dataset under a KMS key
// whose manifest records no encryption, though it is stored under the key,
// was stored again outside KMS, with the operator's credentials. The undo,
// of the bytes prune read and judged, is stored as that manifest was stored
// when prune read it now (#2638 review), here under the key, as the
// compaction is.
func TestUndoIfAncestorChanged_StoresTheUndoAsTheCompaction(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	key := e.newKey(t)
	sse := manifest.StoredSSE{Algorithm: types.ServerSideEncryptionAwsKms, KMSKeyID: key}
	const prefix = "undo-sse-2655"
	ancestor := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "u-anc", Bucket: e.bucket, Prefix: prefix}
	require.NoError(t, ancestor.UploadToS3(ctx, e.s3, true, manifest.StoredUnder(sse)))
	// The version as prune read it: its content records no encryption.
	target := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "u-tgt", Bucket: e.bucket, Prefix: prefix,
		PreviousManifestID: "u-anc", SourcePath: "/cargoship-test-2655/as-read"}
	require.NoError(t, target.UploadToS3(ctx, e.s3, true, manifest.StoredUnder(sse)))
	original, err := target.ToJSON()
	require.NoError(t, err)
	current := manifest.UploadKey(prefix, "u-tgt", manifest.ManifestFileNameGZ)
	bakKey := current + preCompactBackupSuffix
	_, err = e.s3.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(bakKey),
		CopySource: aws.String(e.bucket + "/" + current), ServerSideEncryption: sse.Algorithm,
		SSEKMSKeyId: aws.String(key)})
	require.NoError(t, err)
	compacted := *target
	compacted.PreviousManifestID = ""
	var sent manifest.SentObject
	require.NoError(t, compacted.UploadToS3(ctx, e.s3, true, manifest.RecordSent(&sent), manifest.StoredUnder(sse)))
	// The ancestor reads as rewritten since: its ETag isn't the one read.
	reads := map[string]manifest.ManifestSource{"u-anc": {Bucket: e.bucket,
		Key: manifest.UploadKey(prefix, "u-anc", manifest.ManifestFileNameGZ), ETag: `"0123456789abcdef0123456789abcdef"`}}

	var warn strings.Builder
	err = undoIfAncestorChanged(ctx, &warn, e.s3, e.bucket, prefix, bakKey, "u-tgt", "run-1", []*manifest.Manifest{ancestor},
		reads, &sent, original, &compacted, nil, sse, sse)
	require.Error(t, err)
	require.Contains(t, err.Error(), "so the compaction is undone")
	assert.Equal(t, "u-anc", e.manifestOf(t, prefix, "u-tgt").PreviousManifestID, "the undo is stored")
	assert.Equal(t, sse, e.storedAs2614(t, current), "as the manifest read was stored, not as its content records")
}

// TestCompactAgain_StoresItAsItWasStored pins the #2638 review's fifth point
// for compactAgain: the compaction stored again over its undo, once a
// version the undo builds on is found removed (#1905), was stored as its
// content records, not as prune stored it first.
func TestCompactAgain_StoresItAsItWasStored(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	key := e.newKey(t)
	sse := manifest.StoredSSE{Algorithm: types.ServerSideEncryptionAwsKms, KMSKeyID: key}
	const prefix = "compact-again-sse-2614"
	undone := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "u-tgt", Bucket: e.bucket, Prefix: prefix,
		PreviousManifestID: "u-anc"}
	var undo manifest.SentObject
	require.NoError(t, undone.UploadToS3(ctx, e.s3, true, manifest.RecordSent(&undo), manifest.StoredUnder(sse)))
	compacted := *undone
	compacted.PreviousManifestID = ""

	stored, why := compactAgain(ctx, e.s3, e.bucket, prefix, &compacted, &undo, sse)
	require.True(t, stored, why)
	assert.Empty(t, e.manifestOf(t, prefix, "u-tgt").PreviousManifestID, "the compaction is stored again")
	assert.Equal(t, sse, e.storedAs2614(t, manifest.UploadKey(prefix, "u-tgt", manifest.ManifestFileNameGZ)),
		"as prune stored it first, not as its content records")
}
