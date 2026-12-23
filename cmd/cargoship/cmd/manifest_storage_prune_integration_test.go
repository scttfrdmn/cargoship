//go:build integration

package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// pruneKeepLast runs `dataset prune --keep-last n --force` on datasetID under
// prefix.
func (e *uploadEmulator) pruneKeepLast(t *testing.T, prefix, datasetID string, n string, args ...string) {
	t.Helper()
	c := NewDatasetCmd()
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&out)
	c.SetArgs(append([]string{"prune", "s3://" + e.bucket + "/" + prefix, "--dataset-id", datasetID, "--keep-last", n,
		"--force", "--region", testRegion}, args...))
	c.SilenceUsage = true
	require.NoError(t, c.Execute(), out.String())
}

// TestReaders_AGenuineDatasetAfterAKeyChangeAndAPrune pins #1618: a dataset
// synced under one KMS key and then another, then pruned to its last
// version, was refused. The compacted version, stored under the new key,
// names the pruned version's objects, stored under the old key in a root
// whose manifest prune deleted. The guard judged those objects against the
// compacted manifest, which isn't under their key: plain verify said "not
// trusted", verify --deep failed, and restore wrote one file and exited 1.
// They are accepted on the word of the version that names them, when that
// version is itself stored under the key of its own data.
//
// #2752: the prune compacts the head under the new key, which the chain's
// base, under the old, doesn't show, so it takes the operator's word for
// it once: --kms-key-id naming it. Without it the prune is refused and
// changes nothing.
func TestReaders_AGenuineDatasetAfterAKeyChangeAndAPrune(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	k1, k2 := e.newKey(t), e.newKey(t)
	want := map[string]string{
		"a.txt": "cargoship-test 1618 a\n",
		"b.txt": "cargoship-test 1618 b\n",
		"c.txt": "cargoship-test 1618 c\n",
	}
	src := writeSourceTree(t, map[string]string{"a.txt": want["a.txt"], "b.txt": want["b.txt"]})
	const prefix = "prune1618"
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k1))
	touchFile(t, src, "c.txt", want["c.txt"], time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k2))

	ms, unreadable, err := listUploadManifestsChecked(context.Background(), e.s3, e.kms, e.bucket, prefix)
	require.NoError(t, err)
	require.Empty(t, unreadable)
	require.Len(t, ms, 2)
	head, v1 := ms[0], ms[1]
	if v1.VersionOrdinal > head.VersionOrdinal {
		head, v1 = v1, head
	}
	t.Run("prune without --kms-key-id is refused", func(t *testing.T) {
		before := e.keys(t, prefix)
		out, err := e.prune2614(t, prefix, head.DatasetID)
		t.Log(out)
		require.Error(t, err, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, refusal2752(head.UploadID, k2))
		assert.ErrorContains(t, err, "version "+v1.UploadID+", the base of its chain, shows its data under KMS key "+k1)
		assert.ErrorContains(t, err, "pass --kms-key-id "+k2+" or --trust-manifest-key "+k2)
		assert.ErrorContains(t, err, "once a change of key")
		assert.Equal(t, before, e.keys(t, prefix), "nothing is stored, and nothing deleted")
	})
	e.pruneKeepLast(t, prefix, head.DatasetID, "1", "--kms-key-id", k2)

	// What #1618 is about: the compacted version names the pruned one's
	// objects, and the pruned one's manifest is gone.
	compacted, err := manifest.DownloadFromS3WithDecryption(context.Background(), e.s3, e.kms, e.bucket, prefix, head.UploadID)
	require.NoError(t, err)
	require.Empty(t, compacted.PreviousManifestID, "the kept version is compacted")
	namesV1 := false
	for _, f := range compacted.Files {
		namesV1 = namesV1 || strings.Contains(f.S3Key, "/uploads/"+v1.UploadID+"/")
	}
	require.True(t, namesV1, "the compacted version names the pruned version's objects")
	for _, k := range e.keys(t, prefix) {
		require.NotContains(t, k, v1.UploadID+"/manifest", "the pruned version's manifest is deleted")
	}

	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + head.UploadID
	t.Run("verify", func(t *testing.T) {
		out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion)
		t.Log(out)
		require.NoError(t, err, out)
		assert.NotContains(t, out, "not trusted")
	})
	t.Run("verify --deep", func(t *testing.T) {
		out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
		t.Log(out)
		require.NoError(t, err, out)
		assert.Contains(t, out, "Deep verification PASS")
		assert.NotContains(t, out, "not trusted")
	})
	t.Run("restore", func(t *testing.T) {
		dest := t.TempDir()
		out, err := runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
		t.Log(out)
		require.NoError(t, err, out)
		for name, body := range want {
			got, err := os.ReadFile(filepath.Join(dest, name))
			require.NoError(t, err, out)
			assert.Equal(t, body, string(got))
		}
	})
	t.Run("download", func(t *testing.T) {
		dest := t.TempDir()
		out, err := runOut(t, NewDownloadCmd(), url, dest, "--region", testRegion)
		t.Log(out)
		require.NoError(t, err, out)
		for name, body := range want {
			got, err := os.ReadFile(filepath.Join(dest, name))
			require.NoError(t, err, out)
			assert.Equal(t, body, string(got))
		}
	})

	// It must not reopen #1615: a plaintext manifest planted in the compacted
	// version's place, naming the pruned version's objects and none of its
	// own, is still refused.
	t.Run("a planted manifest over it is refused", func(t *testing.T) {
		planted := *compacted
		planted.Files = nil
		for _, f := range compacted.Files {
			if strings.Contains(f.S3Key, "/uploads/"+v1.UploadID+"/") {
				planted.Files = append(planted.Files, f)
			}
		}
		planted.Chunks = nil
		for _, c := range compacted.Chunks {
			if strings.Contains(c.S3Key, "/uploads/"+v1.UploadID+"/") {
				planted.Chunks = append(planted.Chunks, c)
			}
		}
		planted.TotalFiles, planted.TotalChunks = int64(len(planted.Files)), len(planted.Chunks)
		planted.TotalBytes = 0
		for _, f := range planted.Files {
			planted.TotalBytes += f.Size
		}
		planted.Encryption = nil
		data, err := planted.ToJSONCompressed()
		require.NoError(t, err)
		e.putObject(t, manifest.UploadKey(prefix, head.UploadID, manifest.ManifestFileNameGZ), string(data))

		out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
		t.Log(out)
		require.Error(t, err, out)
		assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
		dest := t.TempDir()
		out, err = runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
		t.Log(out)
		require.Error(t, err, out)
		assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
		assertNoFiles(t, dest)
	})
}
