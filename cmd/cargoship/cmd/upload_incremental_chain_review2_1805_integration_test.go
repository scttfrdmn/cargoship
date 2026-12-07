//go:build integration

package cmd

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// unchangedResult parses the --json result upload printed in out.
func unchangedResult(t *testing.T, out string) (uploadID string, unchanged bool) {
	t.Helper()
	var res struct {
		UploadID  string `json:"upload_id"`
		Unchanged bool   `json:"unchanged"`
	}
	start := strings.LastIndex(out, "{\n  \"upload_id\"")
	require.GreaterOrEqual(t, start, 0, "the JSON result is printed:\n%s", out)
	require.NoError(t, json.Unmarshal([]byte(out[start:]), &res), out)
	return res.UploadID, res.Unchanged
}

// TestUpload_IncrementalChecksTheVersionsItSkipsFilesOn pins #1805 review
// round 2, first finding: the chain comparison (#1723) skipped files on the
// word of the versions before --prev-manifest's, which nothing checked.
// #1746 checks --prev-manifest's own data objects, and the chain was judged
// only once the scan found changes. Each case is the reviewer's probe; main,
// which compared with --prev-manifest's own files, got both right.
func TestUpload_IncrementalChecksTheVersionsItSkipsFilesOn(t *testing.T) {
	t.Run("an earlier version's data object deleted (PA)", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "incremental-chain-1805-pa"
		src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1805 a\n", "b.txt": "cargoship-test 1805 b\n"})
		_, err := e.upload(t, src, prefix)
		require.NoError(t, err)
		v1 := e.newUploadID(t, prefix)
		touchFile(t, src, "a.txt", "cargoship-test 1805 a, v2\n", time.Now().Add(-time.Hour))
		_, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v1))
		require.NoError(t, err)
		v2 := e.newUploadID(t, prefix, v1)
		require.Equal(t, []string{"a.txt"}, e.ownFiles(t, prefix, v2))
		var b []string
		for _, k := range e.keys(t, prefix+"/uploads/"+v1) {
			if strings.HasSuffix(k, "/b.txt") {
				b = append(b, k)
			}
		}
		require.Len(t, b, 1, "v1 stores b.txt as its own object")
		e.deleteKeys(t, b...)
		touchFile(t, src, "a.txt", "cargoship-test 1805 a, v3\n", time.Now().Add(-30*time.Minute))

		out, err := e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v2))
		require.NoError(t, err, out)
		v3 := e.newUploadID(t, prefix, v1, v2)
		assert.ElementsMatch(t, []string{"a.txt", "b.txt"}, e.ownFiles(t, prefix, v3),
			"b.txt's object is gone, so it is uploaded again, as main does")
		assert.Contains(t, out, "Comparing with the files upload "+v2+" itself records instead")
		assert.Contains(t, out, b[0])
	})

	t.Run("an earlier version's manifest put back without its key, and no changes (PB)", func(t *testing.T) {
		e := newUploadEmulator(t)
		k := e.newKey(t)
		const prefix = "incremental-chain-1805-pb"
		src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1805 a\n", "b.txt": "cargoship-test 1805 b\n"})
		_, err := e.upload(t, src, prefix, "--kms-key-id", k)
		require.NoError(t, err)
		v1 := e.newUploadID(t, prefix)
		touchFile(t, src, "a.txt", "cargoship-test 1805 a, v2\n", time.Now().Add(-time.Hour))
		_, err = e.upload(t, src, prefix, "--kms-key-id", k, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v1))
		require.NoError(t, err)
		v2 := e.newUploadID(t, prefix, v1)
		e.reputWithoutSSE(t, manifest.UploadKey(prefix, v1, manifest.ManifestFileNameGZ))

		out, err := e.upload(t, src, prefix, "--kms-key-id", k, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v2))
		require.Error(t, err, "nothing changed, and a restore of v2 is refused, so the run is too:\n%s", out)
		assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
		assert.ElementsMatch(t, []string{v1, v2}, versionsUnder(t, e, prefix), "no version is written")
	})
}

// TestUpload_IncrementalReadsAnEncryptedChain pins #1805 review round 2, N2:
// the versions before --prev-manifest's are read as a restore reads them
// (guarded.fetcherFor), so an encrypted chain is compared with too. Nothing
// sent one through the comparison: with a plain fetcher, which can't read an
// encrypted manifest, every test passed, and this run uploaded b.txt again.
func TestUpload_IncrementalReadsAnEncryptedChain(t *testing.T) {
	e := newUploadEmulator(t)
	k := e.newKey(t)
	const prefix = "incremental-chain-1805-encrypted"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1805 a\n", "b.txt": "cargoship-test 1805 b\n"})
	enc := []string{"--kms-key-id", k, "--encrypt-manifest"}
	_, err := e.upload(t, src, prefix, enc...)
	require.NoError(t, err)
	v1 := e.newUploadID(t, prefix)
	touchFile(t, src, "a.txt", "cargoship-test 1805 a, v2\n", time.Now().Add(-time.Hour))
	_, err = e.upload(t, src, prefix, append(enc, "--incremental", "--prev-manifest", e.decryptedPrevManifestFile(t, prefix, v1))...)
	require.NoError(t, err)
	v2 := e.newUploadID(t, prefix, v1)

	out, err := e.upload(t, src, prefix, append(enc, "--incremental", "--prev-manifest", e.decryptedPrevManifestFile(t, prefix, v2), "--json")...)
	require.NoError(t, err, out)
	id, unchanged := unchangedResult(t, out)
	assert.True(t, unchanged, "nothing changed since v2, whose chain is encrypted:\n%s", out)
	assert.Empty(t, id)
	assert.NotContains(t, out, "Comparing with the files upload")
	assert.ElementsMatch(t, []string{v1, v2}, versionsUnder(t, e, prefix), "no version is written")
}
