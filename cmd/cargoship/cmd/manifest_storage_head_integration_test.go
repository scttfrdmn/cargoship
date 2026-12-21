//go:build integration

package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// emptyHead is what plantEmptyHead writes in place of a version's manifest.
type emptyHead struct {
	deleted   []string // DeletedPaths
	prev      string   // PreviousManifestID; "" keeps the genuine one
	noDataset bool     // record no DatasetID, as a manifest written before #521
	source    string   // SourcePath; "" keeps the genuine one
}

// plantEmptyHead replaces version id's encrypted manifest with a plaintext
// one that names no data at all, as an attacker who can write to the bucket
// but can't use its KMS key would (#1615): no files, no chunks, zeroed shard
// statistics, and h's tombstones and parent. Every object read through it
// then lives under another version's root. The planted object is stored
// under the bucket's default encryption.
func (e *uploadEmulator) plantEmptyHead(t *testing.T, prefix, id string, h emptyHead) {
	t.Helper()
	ctx := context.Background()
	m, err := manifest.DownloadFromS3WithDecryption(ctx, e.s3, e.kms, e.bucket, prefix, id)
	require.NoError(t, err)
	m.Encryption = nil
	m.Files, m.Chunks = nil, nil
	m.TotalFiles, m.TotalBytes, m.TotalChunks = 0, 0, 0
	for i := range m.Shards {
		m.Shards[i].ChunkCount, m.Shards[i].FileCount = 0, 0
		m.Shards[i].UncompressedSize, m.Shards[i].CompressedSize = 0, 0
		m.Shards[i].ChunkKeys = nil
	}
	m.DeletedPaths = h.deleted
	if h.prev != "" {
		m.PreviousManifestID = h.prev
	}
	if h.noDataset {
		m.DatasetID, m.VersionOrdinal = "", 0
	}
	if h.source != "" {
		m.SourcePath = h.source
	}
	planted, err := m.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)), Body: bytes.NewReader(planted)})
	require.NoError(t, err)
	e.deleteKeys(t, manifest.UploadKey(prefix, id, manifest.EncryptedManifestFileNameGZ))
}

// pathOf returns the path m records for the file named base.
func pathOf(t *testing.T, m *manifest.Manifest, base string) string {
	t.Helper()
	for _, f := range m.Files {
		if filepath.Base(f.Path) == base {
			return f.Path
		}
	}
	require.Failf(t, "no such file", "%s in upload %s", base, m.UploadID)
	return ""
}

// assertEveryReaderRefuses runs each reader of url and checks that it refuses
// the manifest as not trusted: verify --deep fails, plain verify warns,
// restore, download and browse write nothing, and the shell's get says why;
// a dry run of restore or download exits 1 as they do (#2617). file is a
// file the manifest resolves to, as the shell names it.
func assertEveryReaderRefuses(t *testing.T, url, file string) {
	t.Helper()
	assertDryRunsRefuse(t, url)
	t.Run("verify --deep", func(t *testing.T) {
		out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
		t.Log(out)
		require.Error(t, err, "verify --deep must refuse the plaintext HEAD:\n%s", out)
		assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
		assert.NotContains(t, out, "Deep verification PASS")
	})
	t.Run("verify", func(t *testing.T) {
		out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion)
		t.Log(out)
		require.NoError(t, err, "plain verify's exit code is the manifest's consistency:\n%s", out)
		assert.Contains(t, out, "verify --deep refuses this manifest")
	})
	t.Run("restore", func(t *testing.T) {
		dest := t.TempDir()
		out, err := runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
		t.Log(out)
		require.Error(t, err, "restore must refuse the plaintext HEAD:\n%s", out)
		assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
		assertNoFiles(t, dest)
	})
	t.Run("download", func(t *testing.T) {
		dest := t.TempDir()
		out, err := runOut(t, NewDownloadCmd(), url, dest, "--region", testRegion)
		t.Log(out)
		require.Error(t, err, "download must refuse it:\n%s", out)
		assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
		assertNoFiles(t, dest)
	})
	t.Run("browse", func(t *testing.T) {
		dest := t.TempDir()
		out, err := runOut(t, newBrowseCmd(selectAllFiles), url, dest, "--region", testRegion)
		t.Log(out)
		require.Error(t, err, "browse must refuse it:\n%s", out)
		assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
		assertNoFiles(t, dest)
	})
	t.Run("shell get", func(t *testing.T) {
		dest := t.TempDir()
		out, err := shellGet(t, url, file, dest)
		t.Log(out)
		require.NoError(t, err, "the shell carries on after a refused get:\n%s", out)
		assert.Contains(t, out, "it is not trusted")
		assertNoFiles(t, dest)
	})
}

// TestReaders_RefuseAPlaintextHeadThatNamesNoDataOfItsOwn pins #1615 (a):
// #1560 judged each data object against the manifest of the version whose
// root holds it. A plaintext HEAD planted over a dataset, naming no data of
// its own, was never judged: every object read through it is under v1's
// root, whose manifest is encrypted. verify --deep passed, restore exited 0
// with c.txt lost and b.txt tombstoned, and plain verify said nothing.
func TestReaders_RefuseAPlaintextHeadThatNamesNoDataOfItsOwn(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{
		"a.txt": "cargoship-test 1615 a\n",
		"b.txt": "cargoship-test 1615 b\n",
	})
	const prefix = "head1615"
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key, "--encrypt-manifest"))
	touchFile(t, src, "c.txt", "cargoship-test 1615 c\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key, "--encrypt-manifest"))
	vs := encryptedVersions(t, e, prefix)
	require.Len(t, vs, 2)
	v1, v2 := vs[0], vs[1]
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2.UploadID

	e.plantEmptyHead(t, prefix, v2.UploadID, emptyHead{deleted: []string{pathOf(t, v1, "b.txt")}})
	assertEveryReaderRefuses(t, url, "a.txt")

	t.Run("trusted on request", func(t *testing.T) {
		out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--trust-plaintext-manifest", "--region", testRegion)
		t.Log(out)
		require.NoError(t, err, out)
		assert.Contains(t, out, "trusted on request")
	})
}

// TestReaders_RefuseAPlaintextHeadChainedToAnotherUpload pins #1615 (b): an
// encrypted upload X whose manifest is replaced by a plaintext one with no
// files and PreviousManifestID set to an unrelated upload Y. ResolveChain
// followed the link without checking the dataset, and the guard judged Y's
// objects against Y's encrypted manifest, so verify --deep passed and restore
// wrote Y's files as X's.
func TestReaders_RefuseAPlaintextHeadChainedToAnotherUpload(t *testing.T) {
	e := newUploadEmulator(t)
	key := e.newKey(t)
	const prefix = "chain1615"
	_, err := e.upload(t, writeSourceTree(t, map[string]string{"x.txt": "cargoship-test 1615 x\n"}), prefix,
		"--kms-key-id", key, "--encrypt-manifest")
	require.NoError(t, err)
	x := uploadIDFromKeys(t, prefix, e.keys(t, prefix))
	_, err = e.upload(t, writeSourceTree(t, map[string]string{"y.txt": "cargoship-test 1615 y\n"}), prefix,
		"--kms-key-id", key, "--encrypt-manifest")
	require.NoError(t, err)
	y := e.newUploadID(t, prefix, x)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + x
	ym, err := manifest.DownloadFromS3WithDecryption(context.Background(), e.s3, e.kms, e.bucket, prefix, y)
	require.NoError(t, err)

	t.Run("the planted manifest records its own dataset", func(t *testing.T) {
		e.plantEmptyHead(t, prefix, x, emptyHead{prev: y, source: ym.SourcePath})
		for _, c := range []struct {
			name string
			args []string
		}{
			{"verify", []string{url, "--region", testRegion}},
			{"verify --deep", []string{url, "--deep", "--region", testRegion}},
		} {
			out, err := runOut(t, NewVerifyCmd(), c.args...)
			t.Log(out)
			require.Error(t, err, "%s must refuse a chain into another dataset:\n%s", c.name, out)
			assert.ErrorIs(t, err, manifest.ErrChainDatasetMismatch, c.name)
			assert.NotContains(t, out, "PASS", c.name)
		}
		for _, c := range []struct {
			name string
			cmd  func() *cobra.Command
		}{
			{"restore", NewRestoreCmd},
			{"download", NewDownloadCmd},
			{"browse", func() *cobra.Command { return newBrowseCmd(selectAllFiles) }},
		} {
			dest := t.TempDir()
			args := []string{url, dest, "--region", testRegion}
			if c.name == "restore" {
				args = append(args, "--all")
			}
			out, err := runOut(t, c.cmd(), args...)
			t.Log(out)
			require.Error(t, err, "%s must refuse it:\n%s", c.name, out)
			assert.ErrorIs(t, err, manifest.ErrChainDatasetMismatch, c.name)
			assertNoFiles(t, dest)
		}
	})

	t.Run("the planted manifest records no dataset", func(t *testing.T) {
		// A manifest written before #521 records none, so the chain can't be
		// checked that way; the guard refuses it. Its source path is Y's, so
		// Y's files would be written as X's own.
		e.plantEmptyHead(t, prefix, x, emptyHead{prev: y, noDataset: true, source: ym.SourcePath})
		assertEveryReaderRefuses(t, url, "y.txt")
	})
}

// assertNoFiles fails when anything was written under dir.
func assertNoFiles(t *testing.T, dir string) {
	t.Helper()
	var found []string
	require.NoError(t, filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			found = append(found, p)
		}
		return err
	}))
	assert.Empty(t, found, "nothing may be written through a refused chain")
}

// TestReaders_GenuinePlaintextChainsStillRead pins what #1615 must keep: a
// dataset synced with --kms-key-id and no --encrypt-manifest has plaintext
// manifests, each stored under its data key. Its HEAD names data of its own
// only some of the time: a --track-deletes run whose only change was a
// deletion names none, and a sync after the key was changed names data under
// the new key over data under the old one. Each reads as before, and plain
// verify doesn't warn.
func TestReaders_GenuinePlaintextChainsStillRead(t *testing.T) {
	cases := []struct {
		name   string
		second func(t *testing.T, e *uploadEmulator, src, key string) (args []string)
		want   map[string]string // files restored, by name; "" means absent
	}{
		{
			name: "a deletion-only version names no data of its own",
			second: func(t *testing.T, e *uploadEmulator, src, key string) []string {
				require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))
				return []string{"--kms-key-id", key, "--track-deletes"}
			},
			want: map[string]string{"a.txt": "cargoship-test 1615 genuine a\n", "b.txt": ""},
		},
		{
			name: "the key changed between versions",
			second: func(t *testing.T, e *uploadEmulator, src, _ string) []string {
				touchFile(t, src, "c.txt", "cargoship-test 1615 genuine c\n", time.Now().Add(-time.Hour))
				return []string{"--kms-key-id", e.newKey(t)}
			},
			want: map[string]string{"a.txt": "cargoship-test 1615 genuine a\n", "b.txt": "cargoship-test 1615 genuine b\n",
				"c.txt": "cargoship-test 1615 genuine c\n"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			key := e.newKey(t)
			src := writeSourceTree(t, map[string]string{
				"a.txt": "cargoship-test 1615 genuine a\n",
				"b.txt": "cargoship-test 1615 genuine b\n",
			})
			const prefix = "genuine1615"
			require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key))
			require.NoError(t, e.sync(t, src, prefix, tc.second(t, e, src, key)...))
			ms, unreadable, err := listUploadManifestsChecked(context.Background(), e.s3, e.kms, e.bucket, prefix)
			require.NoError(t, err)
			require.Empty(t, unreadable)
			require.Len(t, ms, 2, "the second sync writes a version")
			head := ms[0]
			if ms[1].VersionOrdinal > head.VersionOrdinal {
				head = ms[1]
			}
			require.NotEmpty(t, head.PreviousManifestID)
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + head.UploadID

			out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion)
			require.NoError(t, err, out)
			assert.NotContains(t, out, "not trusted", out)
			out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
			require.NoError(t, err, out)
			assert.Contains(t, out, "Deep verification PASS")
			assert.NotContains(t, out, "not trusted", out)

			dest := t.TempDir()
			out, err = runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
			require.NoError(t, err, out)
			for name, want := range tc.want {
				p := filepath.Join(dest, name)
				if want == "" {
					assert.NoFileExists(t, p)
					continue
				}
				got, err := os.ReadFile(p)
				require.NoError(t, err, out)
				assert.Equal(t, want, string(got))
			}
		})
	}
}
