//go:build integration

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/tui"
)

// selectAllFiles stands in for browse's terminal UI: it selects every file
// and takes the destination given on the command line.
func selectAllFiles(m *manifest.Manifest, destHint string) (*tui.RestoreResult, error) {
	res := &tui.RestoreResult{DestDir: destHint}
	for _, f := range m.Files {
		res.SelectedPaths = append(res.SelectedPaths, f.Path)
	}
	return res, nil
}

// kmsUpload uploads a.txt and b.txt under a new KMS key with args, and
// returns the upload's URL.
func kmsUpload(t *testing.T, e *uploadEmulator, prefix string, args ...string) string {
	t.Helper()
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{
		"a.txt": "cargoship-test 1581 a\n",
		"b.txt": "cargoship-test 1581 b\n",
	})
	_, err := e.upload(t, src, prefix, append([]string{"--kms-key-id", key}, args...)...)
	require.NoError(t, err)
	id := uploadIDFromKeys(t, prefix, e.keys(t, prefix))
	return "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
}

// shellGet runs the archive shell on url with a get of file into dest. The
// shell splits its input on spaces, and a TMPDIR may have one, so get writes
// to its default destination, the working directory, and that is dest.
func shellGet(t *testing.T, url, file, dest string, args ...string) (string, error) {
	t.Helper()
	t.Chdir(dest)
	return runWithStdin(t, "get "+file+"\nexit\n", NewShellCmd(),
		append([]string{url, "--region", testRegion}, args...)...)
}

// TestReaders_RefuseAPlaintextManifestOverKMSData pins #1581: #1560 made
// verify --deep and restore refuse a plaintext manifest stored without its
// data's KMS key, the one an attacker who can write to the bucket but can't
// use the key plants over an --encrypt-manifest upload's. download (and dvc
// through it), browse and the shell's get still restored what it listed,
// with exit 0, and plain verify passed it without a word.
func TestReaders_RefuseAPlaintextManifestOverKMSData(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	const prefix = "downgrade1581"
	url := kmsUpload(t, e, prefix, "--encrypt-manifest")
	e.plantPlaintextManifest(t, prefix, filepath.Base(url), "b.txt")

	t.Run("download", func(t *testing.T) {
		dest := t.TempDir()
		out, err := runOut(t, NewDownloadCmd(), url, dest, "--region", testRegion)
		t.Log(out)
		require.Error(t, err, "download must refuse a plaintext manifest stored without its data's KMS key:\n%s", out)
		assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
		assert.NoFileExists(t, filepath.Join(dest, "a.txt"), "nothing is written from a manifest that isn't trusted")

		out, err = runOut(t, NewDownloadCmd(), url, dest, "--trust-plaintext-manifest", "--region", testRegion)
		require.NoError(t, err, out)
		assert.Contains(t, out, "trusted on request")
		assert.FileExists(t, filepath.Join(dest, "a.txt"))
	})

	t.Run("browse", func(t *testing.T) {
		dest := t.TempDir()
		out, err := runOut(t, newBrowseCmd(selectAllFiles), url, dest, "--region", testRegion)
		t.Log(out)
		require.Error(t, err, "browse must refuse it too:\n%s", out)
		assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
		assert.NoFileExists(t, filepath.Join(dest, "a.txt"))

		out, err = runOut(t, newBrowseCmd(selectAllFiles), url, dest, "--trust-plaintext-manifest", "--region", testRegion)
		require.NoError(t, err, out)
		assert.Contains(t, out, "trusted on request")
		assert.FileExists(t, filepath.Join(dest, "a.txt"))
	})

	t.Run("shell get", func(t *testing.T) {
		dest := t.TempDir()
		out, err := shellGet(t, url, "a.txt", dest)
		t.Log(out)
		require.NoError(t, err, "the shell carries on after a refused get:\n%s", out)
		assert.Contains(t, out, "it is not trusted", "get says why it wrote nothing")
		assert.Contains(t, out, "--trust-plaintext-manifest")
		assert.NotContains(t, out, "Restored →")
		assert.NoFileExists(t, filepath.Join(dest, "a.txt"))

		out, err = shellGet(t, url, "a.txt", dest, "--trust-plaintext-manifest")
		require.NoError(t, err, out)
		assert.Contains(t, out, "trusted on request")
		assert.FileExists(t, filepath.Join(dest, "a.txt"))
	})

	t.Run("shell cat", func(t *testing.T) {
		// cat and head read through the same extractor as get.
		out, err := runWithStdin(t, "cat a.txt\nexit\n", NewShellCmd(), url, "--region", testRegion)
		t.Log(out)
		require.NoError(t, err, out)
		assert.Contains(t, out, "it is not trusted")
		assert.NotContains(t, out, "cargoship-test 1581 a", "cat prints nothing read through it")
	})

	t.Run("verify", func(t *testing.T) {
		// Plain verify reads no data, so it can't refuse; it says --deep would.
		out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion)
		t.Log(out)
		require.NoError(t, err, "plain verify's exit code is the manifest's consistency:\n%s", out)
		assert.Contains(t, out, "verify --deep refuses this manifest")
		assert.Contains(t, out, "--trust-plaintext-manifest")

		out, err = runOut(t, NewVerifyCmd(), url, "--trust-plaintext-manifest", "--region", testRegion)
		require.NoError(t, err, out)
		assert.Contains(t, out, "trusted on request")
		assert.NotContains(t, out, "verify --deep refuses this manifest")
	})
}

// TestReaders_KMSDataWithAPlaintextManifest pins the legal combination #1581
// must keep: --kms-key-id without --encrypt-manifest writes a plaintext
// manifest, stored under the data key. Each reader reads it as before, and
// plain verify doesn't warn.
func TestReaders_KMSDataWithAPlaintextManifest(t *testing.T) {
	e := newUploadEmulator(t)
	url := kmsUpload(t, e, "kmsdata1581")
	const want = "cargoship-test 1581 b\n"

	t.Run("download", func(t *testing.T) {
		dest := t.TempDir()
		out, err := runOut(t, NewDownloadCmd(), url, dest, "--region", testRegion)
		require.NoError(t, err, out)
		got, err := os.ReadFile(filepath.Join(dest, "b.txt"))
		require.NoError(t, err, out)
		assert.Equal(t, want, string(got))
	})
	t.Run("browse", func(t *testing.T) {
		dest := t.TempDir()
		out, err := runOut(t, newBrowseCmd(selectAllFiles), url, dest, "--region", testRegion)
		require.NoError(t, err, out)
		got, err := os.ReadFile(filepath.Join(dest, "b.txt"))
		require.NoError(t, err, out)
		assert.Equal(t, want, string(got))
	})
	t.Run("shell get", func(t *testing.T) {
		dest := t.TempDir()
		out, err := shellGet(t, url, "b.txt", dest)
		require.NoError(t, err, out)
		assert.Contains(t, out, "Restored →")
		got, err := os.ReadFile(filepath.Join(dest, "b.txt"))
		require.NoError(t, err, out)
		assert.Equal(t, want, string(got))
	})
	t.Run("verify", func(t *testing.T) {
		out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion)
		require.NoError(t, err, out)
		assert.NotContains(t, out, "refuses this manifest")
		assert.NotContains(t, out, "not trusted")
	})
}
