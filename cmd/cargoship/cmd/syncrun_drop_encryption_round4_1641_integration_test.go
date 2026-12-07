//go:build integration

package cmd

import (
	"bytes"
	"context"
	"path"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRunOneSync_DropEncryptionAtExpiryStartsANewDataset pins #1762's
// round-4 review. At expiry the cycle's full version continues the dataset
// the cache entry names (prev.identity). drop_encryption must start a new
// dataset there too, at ordinal 1: a full version that kept the identity
// would extend the encrypted dataset with a plaintext version.
func TestRunOneSync_DropEncryptionAtExpiryStartsANewDataset(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	p.enc = syncEncryption{kmsKeyID: key, encryptManifest: true, kmsClient: e.kms}
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	expireToAFullVersion(t, e, p)
	encKeys := e.keysUnder(t, p.prefix, first.Result.UploadID)
	p.enc = syncEncryption{kmsClient: e.kms}
	p.dropEncryption = true
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("ParentWarning=%q", res.ParentWarning)
	assert.Equal(t, manifest.SyncTypeFull, res.SyncType)
	assert.Contains(t, res.ParentWarning, "new dataset")
	assert.Contains(t, res.ParentWarning, first.Result.UploadID)
	// #1757 round 1, M16: the entry couldn't be re-validated, but the new
	// dataset leaves nothing of the old one out, so there is no word of it.
	assert.NotContains(t, res.ParentWarning, "had expired")

	fresh, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, res.Result.UploadID)
	require.NoError(t, err, "a plaintext manifest")
	assert.Nil(t, fresh.Encryption)
	id, err := manifest.DatasetIDOf(ctx, fresh, nil)
	require.NoError(t, err)
	assert.Equal(t, res.Result.UploadID, id, "a dataset of its own, not the encrypted one")
	assert.Equal(t, 1, fresh.VersionOrdinal, "the first version of the new dataset")
	assert.Equal(t, encKeys, e.keysUnder(t, p.prefix, first.Result.UploadID), "the encrypted dataset stays as it was")
}

// TestGhostshipRun_FlagModeDropEncryption pins #1762's round-4 review end to
// end in flag mode: `ghostship run SOURCE_DIR S3_URL --drop-encryption`
// (ghostship_run.go sets the single source's dropEncryption). An encrypted
// cycle, then a cycle without the encryption flags, which is refused and
// names --drop-encryption and not `sync --force`, then a --drop-encryption
// cycle that goes ahead with a new dataset.
func TestGhostshipRun_FlagModeDropEncryption(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	cacheDir := t.TempDir()
	run := func(args ...string) (string, error) {
		t.Helper()
		var out bytes.Buffer
		c := NewGhostshipCmd()
		c.SetArgs(append([]string{"run", src, "s3://" + e.bucket, "--writer-id", "w1", "--once", "--ignore-budget",
			"--region", testRegion, "--manifest-cache-dir", cacheDir}, args...))
		c.SetOut(&out)
		c.SetErr(&out)
		c.SilenceUsage, c.SilenceErrors = true, true
		err := c.Execute()
		return out.String(), err
	}
	const prefix = "writers/w1"

	out, err := run("--kms-key-id", key, "--encrypt-manifest")
	require.NoError(t, err, out)
	ids := versionIDs(t, e, prefix)
	require.Len(t, ids, 1)
	v1 := ids[0]

	touchFile(t, src, "a.txt", "cargoship-test a, v2\n", time.Now().Add(-time.Hour))
	out, err = run()
	t.Logf("refused cycle: err=%v\n%s", err, out)
	refusal := out
	if err != nil {
		refusal += err.Error()
	}
	assert.Contains(t, refusal, "--drop-encryption in flag mode", "the refusal names the flag")
	assert.NotContains(t, refusal, "sync --force", "drop_encryption is the remedy")
	require.Equal(t, []string{v1}, versionIDs(t, e, prefix), "the refused cycle writes no version")

	out, err = run("--drop-encryption")
	require.NoError(t, err, out)
	ids = versionIDs(t, e, prefix)
	require.Len(t, ids, 2, "the --drop-encryption cycle writes a version")
	var v2 string
	for _, id := range ids {
		if id != v1 {
			v2 = id
		}
	}
	fresh, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v2)
	require.NoError(t, err, "a plaintext manifest")
	assert.Nil(t, fresh.Encryption)
	assert.Empty(t, fresh.PreviousManifestID, "it builds on nothing")
	assert.Equal(t, 1, fresh.VersionOrdinal, "a new dataset")
	assert.Len(t, fresh.Files, 2)
}

// versionIDs returns, sorted, the uploads under prefix that hold a final
// manifest, encrypted or not.
func versionIDs(t *testing.T, e *uploadEmulator, prefix string) []string {
	t.Helper()
	seen := map[string]bool{}
	var ids []string
	for _, k := range e.keys(t, prefix) {
		rest, ok := strings.CutPrefix(k, prefix+"/uploads/")
		if !ok {
			continue
		}
		if id, name, ok := strings.Cut(rest, "/"); ok && isFinalManifestName(path.Base(name)) && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}
