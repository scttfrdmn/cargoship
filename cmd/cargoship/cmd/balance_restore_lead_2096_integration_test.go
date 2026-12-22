//go:build integration

package cmd

import (
	"bytes"
	"context"
	"net/http"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBalance_ARestoreThatFailsOnceTheLegacyCopyIsRemovedSaysSo pins the
// #2096 review's L2 lead clause. balance --execute of an upload a release
// before v0.44.0 stored at "<prefix>//uploads/" (#1012) removes the legacy
// copy once its manifest is stored, and stores the manifest again when it no
// longer reads back as stored, as on a store that keeps both keys' bodies in
// one file (bodyFoldingStore, #2715). When that write failed, the error said
// the pre-#1012 copy "could not be removed": it was, and what is at the
// manifest's key now can't be told.
func TestBalance_ARestoreThatFailsOnceTheLegacyCopyIsRemovedSaysSo(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "legacy-restore-fails-2096"
	_, ids, _ := legacyChangingChain(t, e, prefix, 2, 2) // #2629: v2's two files to move
	kept := ids[1]
	key := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)
	// The first write, the rebalanced manifest's, is stored; S3 refuses the
	// second, the restore's.
	fold := &bodyFoldingStore{next: http.DefaultTransport}
	f := &balanceFaults{next: fold, manifestKey: key, manifestReplies: []int{-1, http.StatusForbidden}}

	out, err := e.rebalanceThrough(t, f, prefix, kept)
	require.True(t, fold.folded.Load(), "the manifest's read-back found its body gone with the legacy copy's: %v\n%s", err, out)
	require.Error(t, err, out)
	requireMovedFiles(t, out)
	assert.Contains(t, out, "🧹 Removed the pre-#1012 manifest s3://"+e.bucket+"/"+prefix+"//uploads/"+kept+"/")
	assert.NotContains(t, err.Error(), "could not be removed", "the copy is removed: storing the manifest again failed")
	assert.Contains(t, err.Error(), "rebalanced, but storing the manifest of "+kept+" again, once this run removed its "+
		"pre-#1012 copy, failed, so what is at s3://"+e.bucket+"/"+key+" now can't be told")
	assert.Contains(t, err.Error(), "AccessDenied")
}

// TestBalanceRepair_ARestoreThatFailsOnceTheLegacyCopyIsRemovedSaysSo is the
// same for balance --repair --execute, whose error said the copy "could not
// be removed", that the repair is stored, and to run it again to remove the
// copy.
func TestBalanceRepair_ARestoreThatFailsOnceTheLegacyCopyIsRemovedSaysSo(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "repair-restore-fails-2096"
	_, kept, _ := misbalancedVersion(t, e, prefix, false, func() (map[string]string, []string, string) {
		return legacyChain(t, e, prefix, 2)
	})
	legacy := prefix + "//uploads/" + kept + "/" + manifest.ManifestFileNameGZ
	_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(legacy),
		Body: bytes.NewReader(e.manifestBody(t, prefix, kept))})
	require.NoError(t, err)
	key := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)

	fold := &bodyFoldingStore{next: &repairFaults{id: kept, refuseRestore: true}}
	out, err := e.repairVia(prefix, kept, fold, balanceRepairOptions{execute: true})
	require.True(t, fold.folded.Load(), "the repair's read-back found its body gone with the legacy copy's: %v\n%s", err, out)
	require.Error(t, err, out)
	assert.Contains(t, out, "🧹 Removed the pre-#1012 manifest s3://"+e.bucket+"/"+legacy)
	assert.NotContains(t, err.Error(), "could not be removed", "the copy is removed: storing the repair again failed")
	assert.NotContains(t, err.Error(), "The repair is stored")
	assert.Contains(t, err.Error(), "storing the repaired manifest of "+kept+" again, once balance --repair removed its "+
		"pre-#1012 copy, failed, so what is at s3://"+e.bucket+"/"+key+" now can't be told")
	assert.Contains(t, err.Error(), "AccessDenied")
}
