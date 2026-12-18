//go:build integration

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestSync_AnEncryptedVersionOverACompactedDeletionOnlyVersion pins #2495.
// A dataset synced under K1, then by a deletion-only sync, then pruned to
// its last version, is that version compacted: it names only the pruned
// version's objects, under its root, and stores no data of its own. A sync
// with --encrypt-manifest under K2 over it was judged by nothing, as an
// encrypted version is judged by each version's own data, and the pruned
// version's manifest is gone: the writer built on it, and every read
// trusted the version it sealed, as it would one planted under any key.
// Now the data the compacted version names is its evidence. Under K1, the
// dataset's key, the sync and its reads are as before; under K2, it is a
// change of key, which the writer and each read trust only with both keys.
func TestSync_AnEncryptedVersionOverACompactedDeletionOnlyVersion(t *testing.T) {
	e := newUploadEmulator(t)
	k1, k2 := e.newKey(t), e.newKey(t)
	want := map[string]string{"a.txt": "cargoship-test 2495 a\n", "c.txt": "cargoship-test 2495 c\n"}
	compacted := func(t *testing.T, prefix string) string {
		t.Helper()
		src := writeSourceTree(t, map[string]string{"a.txt": want["a.txt"], "b.txt": "cargoship-test 2495 b\n"})
		require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k1))
		require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))
		require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k1, "--track-deletes"))
		vs := deletionTestVersions(t, e, prefix)
		require.Len(t, vs, 2)
		pruned, head := vs[0], vs[1]
		require.Empty(t, head.Files, "a deletion-only version")
		e.pruneKeepLast(t, prefix, head.DatasetID, "1")
		m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, head.UploadID)
		require.NoError(t, err)
		require.Empty(t, m.PreviousManifestID, "the kept version is compacted")
		require.NotEmpty(t, m.Files)
		for _, f := range m.Files {
			require.Contains(t, f.S3Key, "/uploads/"+pruned.UploadID+"/", "it names only the pruned version's objects")
		}
		for _, k := range e.keys(t, prefix) {
			require.NotContains(t, k, pruned.UploadID+"/manifest", "the pruned version's manifest is deleted")
		}
		touchFile(t, src, "c.txt", want["c.txt"], time.Now().Add(-time.Hour))
		return src
	}
	url := func(prefix, id string) string { return "s3://" + e.bucket + "/" + prefix + "/uploads/" + id }

	t.Run("under the dataset's key", func(t *testing.T) {
		const prefix = "compacted2495-k1"
		src := compacted(t, prefix)
		require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k1, "--encrypt-manifest", "--track-deletes"))
		vs := encryptedVersions(t, e, prefix)
		require.Len(t, vs, 1)
		out, err := runOut(t, NewVerifyCmd(), url(prefix, vs[0].UploadID), "--region", testRegion)
		t.Log(out)
		require.NoError(t, err, out)
		assert.NotContains(t, out, "not trusted")
		assert.Equal(t, want, restoredTree(t, e, prefix, vs[0].UploadID))
	})

	t.Run("under another key", func(t *testing.T) {
		const prefix = "compacted2495-k2"
		src := compacted(t, prefix)
		err := e.sync(t, src, prefix, "--kms-key-id", k2, "--encrypt-manifest", "--track-deletes")
		require.Error(t, err, "a writer under K2 doesn't build on data under K1 it wasn't told to trust")
		assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
		assert.Contains(t, err.Error(), k1)
		require.Empty(t, encryptedVersions(t, e, prefix), "the refused sync wrote no version")

		require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k2, "--encrypt-manifest", "--track-deletes",
			"--trust-manifest-key", k1))
		vs := encryptedVersions(t, e, prefix)
		require.Len(t, vs, 1)
		head := url(prefix, vs[0].UploadID)
		out, err := runOut(t, NewVerifyCmd(), head, "--region", testRegion)
		t.Log(out)
		require.NoError(t, err, out, "plain verify warns")
		assert.Contains(t, out, "The manifest is not trusted")
		assert.Contains(t, out, k1)
		dest := t.TempDir()
		out, err = runOut(t, NewRestoreCmd(), head, dest, "--all", "--region", testRegion)
		require.Error(t, err, out)
		assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
		assert.Contains(t, err.Error(), "--trust-manifest-key "+k1+" --trust-manifest-key "+k2)
		assertNoFiles(t, dest)

		dest = t.TempDir()
		out, err = runOut(t, NewRestoreCmd(), head, dest, "--all", "--trust-manifest-key", k1+","+k2,
			"--region", testRegion)
		require.NoError(t, err, out)
		assert.Contains(t, out, "trusted on request")
		for name, body := range want {
			got, err := os.ReadFile(filepath.Join(dest, name))
			require.NoError(t, err, out)
			assert.Equal(t, body, string(got))
		}
		assert.NoFileExists(t, filepath.Join(dest, "b.txt"), "the deleted file isn't restored")
	})
}
