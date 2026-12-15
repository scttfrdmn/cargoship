//go:build integration

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// encryptedDataset2300 syncs a two-version dataset under key with
// --encrypt-manifest, a.txt and b.txt then c.txt, and returns its versions,
// oldest first.
func encryptedDataset2300(t *testing.T, e *uploadEmulator, prefix, key string) (v1, v2 *manifest.Manifest) {
	t.Helper()
	src := writeSourceTree(t, map[string]string{
		"a.txt": "cargoship-test 2300 a\n",
		"b.txt": "cargoship-test 2300 b\n",
	})
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key, "--encrypt-manifest"))
	touchFile(t, src, "c.txt", "cargoship-test 2300 c\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key, "--encrypt-manifest"))
	vs := encryptedVersions(t, e, prefix)
	require.Len(t, vs, 2)
	return vs[0], vs[1]
}

// sealUnder stores m as its upload's encrypted manifest, sealed under key:
// what someone who may write to the bucket and use key, but not the
// dataset's key, can store.
func (e *uploadEmulator) sealUnder(t *testing.T, m *manifest.Manifest, key string) {
	t.Helper()
	m.Encryption = &manifest.EncryptionMetadata{Enabled: true, DataKMSKeyID: key, ManifestEncrypted: true, ManifestKMSKeyID: key}
	require.NoError(t, m.UploadToS3WithEncryption(context.Background(), e.s3, e.kms, true))
}

// assertMetadataReadersJudgeKeys checks the commands that read the manifests
// of upload url's chain but no data (#2300): dvc export refuses a version
// sealed under another key than the one it builds on, naming key, and writes
// no .dvc file; list, info and the dataset commands show it and warn.
func assertMetadataReadersJudgeKeys(t *testing.T, e *uploadEmulator, prefix, url, datasetID, key string) {
	t.Helper()
	t.Run("dvc export", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "dvc")
		out, err := runOut(t, NewDVCCmd(), "export", url, dir, "--region", testRegion)
		t.Log(out)
		require.Error(t, err, "dvc export must refuse it:\n%s", out)
		assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
		assert.Contains(t, err.Error(), "--trust-manifest-key "+key)
		assert.NoDirExists(t, dir)
	})
	dataset := "s3://" + e.bucket + "/" + prefix
	for _, c := range []struct {
		name string
		cmd  func() *cobra.Command
		args []string
	}{
		{"list", NewListCmd, []string{url}},
		{"info", NewInfoCmd, []string{url}},
		{"dataset list", NewDatasetCmd, []string{"list", dataset}},
		{"dataset versions", NewDatasetCmd, []string{"versions", dataset, "--dataset-id", datasetID}},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, err := runOut(t, c.cmd(), append(c.args, "--region", testRegion)...)
			t.Log(out)
			require.NoError(t, err, out)
			assert.Contains(t, out, "WARNING: a manifest shown is not trusted")
			assert.Contains(t, out, key)
		})
	}
}

// TestReaders_RefuseAManifestResealedUnderAnotherKey pins #2300, repro 1. A
// reader trusted any encrypted manifest it could decrypt, whatever key had
// sealed it. Someone who may write to the bucket and use a second KMS key the
// reader may decrypt with copied v2, tombstoned b.txt in it and sealed it
// under that key: verify --deep printed "authenticated" and PASS, and restore
// --all exited 0 without b.txt. The envelope shows only that its writer could
// use the key it is sealed under, so that key is judged against the
// dataset's: the key of the version v2 builds on, and of v2's own data.
func TestReaders_RefuseAManifestResealedUnderAnotherKey(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key, other := e.newKey(t), e.newKey(t)
	const prefix = "resealed2300"
	v1, v2 := encryptedDataset2300(t, e, prefix, key)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2.UploadID

	forged := *v2
	forged.DeletedPaths = append(append([]string(nil), v2.DeletedPaths...), pathOf(t, v1, "b.txt"))
	e.sealUnder(t, &forged, other)

	assertEveryReaderRefuses(t, url, "a.txt")
	assertMetadataReadersJudgeKeys(t, e, prefix, url, v1.UploadID, other)
	t.Run("the refusal names both keys and the way to trust one", func(t *testing.T) {
		out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
		require.Error(t, err, out)
		assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
		assert.Contains(t, err.Error(), other)
		assert.Contains(t, err.Error(), key)
		assert.Contains(t, err.Error(), "--trust-manifest-key "+other)
		assert.NotContains(t, out, "Deep verification PASS")
	})
}

// TestReaders_RefuseAManifestPlantedFromMetadataUnderAnotherKey pins #2300,
// repro 2: a manifest built from v2's metadata alone (its upload ID, parent,
// dataset, region and checksum algorithm), naming no files or chunks and
// tombstoning b.txt, sealed under another key. verify --deep passed and
// restore exited 0 with only a.txt, so b.txt and c.txt were silently gone; so
// did a restore of one with a blank source root.
func TestReaders_RefuseAManifestPlantedFromMetadataUnderAnotherKey(t *testing.T) {
	e := newUploadEmulator(t)
	key, other := e.newKey(t), e.newKey(t)
	const prefix = "planted2300"
	v1, v2 := encryptedDataset2300(t, e, prefix, key)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2.UploadID

	for _, root := range []string{v2.SourcePath, ""} {
		name := "its source root"
		if root == "" {
			name = "a blank source root"
		}
		t.Run(name, func(t *testing.T) {
			planted := &manifest.Manifest{Version: v2.Version, UploadID: v2.UploadID, Bucket: e.bucket, Prefix: prefix,
				SourcePath: root, PreviousManifestID: v1.UploadID, SyncType: v2.SyncType, DatasetID: v2.DatasetID,
				VersionOrdinal: v2.VersionOrdinal, Region: v2.Region, ChecksumAlgorithm: v2.ChecksumAlgorithm,
				CreatedAt: v2.CreatedAt, DeletedPaths: []string{pathOf(t, v1, "b.txt")}}
			e.sealUnder(t, planted, other)
			if root != "" {
				assertEveryReaderRefuses(t, url, "a.txt")
				assertMetadataReadersJudgeKeys(t, e, prefix, url, v1.UploadID, other)
				return
			}
			// With no root the shell names a.txt by its whole path, which the
			// shell's input, split on spaces, can't hold where TMPDIR has one.
			out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
			require.Error(t, err, out)
			assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
			dest := t.TempDir()
			out, err = runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
			require.Error(t, err, out)
			assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
			assertNoFiles(t, dest)
		})
	}
}

// plantOutsideKMS2300 stores files as anyone who may write to the bucket can:
// uploaded with no KMS key, so under the bucket's default encryption, then
// copied under upload id's root at prefix, and returns a manifest naming
// them there as upload id's, building on no version.
func (e *uploadEmulator) plantOutsideKMS2300(t *testing.T, files map[string]string, prefix, id string) *manifest.Manifest {
	t.Helper()
	const staged = "staged2300"
	require.NoError(t, e.sync(t, writeSourceTree(t, files), staged))
	ms := e.manifestsUnder(t, staged)
	require.Len(t, ms, 1)
	m := ms[0]
	from, to := staged+"/uploads/"+m.UploadID+"/", prefix+"/uploads/"+id+"/"
	for _, k := range e.keys(t, staged) {
		rest, ok := strings.CutPrefix(k, from)
		if !ok || isFinalManifestName(rest) {
			continue
		}
		_, err := e.s3.CopyObject(context.Background(), &s3.CopyObjectInput{Bucket: aws.String(e.bucket),
			CopySource: aws.String(e.bucket + "/" + k), Key: aws.String(to + rest)})
		require.NoError(t, err)
	}
	rekey := func(k string) string { return strings.Replace(k, from, to, 1) }
	for i := range m.Chunks {
		m.Chunks[i].S3Key = rekey(m.Chunks[i].S3Key)
	}
	for i := range m.Files {
		m.Files[i].S3Key = rekey(m.Files[i].S3Key)
	}
	for i := range m.Shards {
		for j := range m.Shards[i].ChunkKeys {
			m.Shards[i].ChunkKeys[j] = rekey(m.Shards[i].ChunkKeys[j])
		}
	}
	m.UploadID, m.Prefix, m.PreviousManifestID = id, prefix, ""
	return m
}

// TestReaders_RefuseAManifestPlantedOverDataOutsideKMS pins #2300 review item
// 2. An encrypted manifest's data was judged only when it was under a KMS
// key: a read of an object outside KMS went unjudged, and so did a version
// whose own data was. So a manifest sealed under another key, building on no
// version and naming files anyone may store under SSE-S3, decided what
// restore wrote: the planter's files, with exit 0. No CargoShip writer since
// v0.43.0 stores an encrypted version's data outside KMS, so it is refused.
func TestReaders_RefuseAManifestPlantedOverDataOutsideKMS(t *testing.T) {
	e := newUploadEmulator(t)
	key, other := e.newKey(t), e.newKey(t)
	const prefix = "outsidekms2300"
	_, v2 := encryptedDataset2300(t, e, prefix, key)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2.UploadID

	planted := e.plantOutsideKMS2300(t, map[string]string{"a.txt": "cargoship-test 2300 planted a\n"}, prefix, v2.UploadID)
	e.sealUnder(t, planted, other)

	assertEveryReaderRefuses(t, url, "a.txt")
	t.Run("the refusal says how the data is stored", func(t *testing.T) {
		out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
		require.Error(t, err, out)
		assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
		assert.Contains(t, err.Error(), "not under a KMS key")
		assert.Contains(t, err.Error(), "store it again under "+other)
		assert.NotContains(t, out, "Deep verification PASS")
	})
	// #2300 review 2: the way past for such data that is the dataset's, as a
	// resume before v0.51.0 that added the key left it (#1527).
	t.Run("trusted with its key, it reads", func(t *testing.T) {
		dest := t.TempDir()
		out, err := runOut(t, NewRestoreCmd(), url, dest, "--all", "--trust-manifest-key", other, "--region", testRegion)
		require.NoError(t, err, out)
		assert.Contains(t, out, "trusted on request (--trust-manifest-key "+other+")")
		got, err := os.ReadFile(filepath.Join(dest, "a.txt"))
		require.NoError(t, err, out)
		assert.Equal(t, "cargoship-test 2300 planted a\n", string(got))
	})
}

// TestReaders_AKeyRotationOfAnEncryptedDatasetIsTrustedOnRequest pins how a
// key rotation of a dataset with --encrypt-manifest reads after #2300. A
// `sync --kms-key-id K2 --encrypt-manifest` over versions under K1 writes a
// version sealed under K2 over one sealed under K1, as #2194's deletion-only
// sync does, and nothing in the bucket tells it from repro 2's planted one:
// its writer needs only to write to the bucket and use K2. So readers refuse
// it, naming K2 and K1. Since #2415 a change of key is trusted only when
// both keys are, so it takes --trust-manifest-key K1 and K2, and the versions
// after it, under K2 too, need nothing more. A rotation by a full version
// (sync --force) builds on no version under K1, and reads as it is. Since
// #2363 the writer refuses the same link, from its key K2 to K1, until
// --trust-manifest-key K1 says K1 is the dataset's, on each run while a
// version under K1 is in the chain.
func TestReaders_AKeyRotationOfAnEncryptedDatasetIsTrustedOnRequest(t *testing.T) {
	e := newUploadEmulator(t)
	k1, k2 := e.newKey(t), e.newKey(t)
	const prefix = "rotated2300"
	src := writeSourceTree(t, map[string]string{
		"a.txt": "cargoship-test 2300 rotation a\n",
		"b.txt": "cargoship-test 2300 rotation b\n",
	})
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k1, "--encrypt-manifest"))
	require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))
	err := e.sync(t, src, prefix, "--kms-key-id", k2, "--encrypt-manifest", "--track-deletes")
	require.Error(t, err, "a writer under K2 doesn't build on a version under K1 it wasn't told to trust")
	assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
	assert.Contains(t, err.Error(), "--trust-manifest-key "+k1)
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k2, "--encrypt-manifest", "--track-deletes", "--trust-manifest-key", k1))
	vs := encryptedVersions(t, e, prefix)
	require.Len(t, vs, 2)
	head := vs[1]
	require.Empty(t, head.Files, "a deletion-only version, #2194's")
	url := func(id string) string { return "s3://" + e.bucket + "/" + prefix + "/uploads/" + id }

	t.Run("refused without the trust", func(t *testing.T) {
		out, err := runOut(t, NewVerifyCmd(), url(head.UploadID), "--deep", "--region", testRegion)
		t.Log(out)
		require.Error(t, err, out)
		assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
		assert.Contains(t, err.Error(), "--trust-manifest-key "+k1+" --trust-manifest-key "+k2)
		dest := t.TempDir()
		out, err = runOut(t, NewRestoreCmd(), url(head.UploadID), dest, "--all", "--region", testRegion)
		require.Error(t, err, out)
		assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
		assertNoFiles(t, dest)
	})
	both := k1 + "," + k2
	t.Run("trusted on request", func(t *testing.T) {
		out, err := runOut(t, NewVerifyCmd(), url(head.UploadID), "--deep", "--trust-manifest-key", both, "--region", testRegion)
		t.Log(out)
		require.NoError(t, err, out)
		assert.Contains(t, out, "Deep verification PASS")
		assert.Contains(t, out, "trusted on request")
		dest := t.TempDir()
		out, err = runOut(t, NewRestoreCmd(), url(head.UploadID), dest, "--all", "--trust-manifest-key", both, "--region", testRegion)
		require.NoError(t, err, out)
		assert.Contains(t, out, "trusted on request")
		dir := filepath.Join(t.TempDir(), "dvc")
		out, err = runOut(t, NewDVCCmd(), "export", url(head.UploadID), dir, "--trust-manifest-key", both, "--region", testRegion)
		require.NoError(t, err, out)
		assert.Contains(t, out, "trusted on request")
		out, err = runOut(t, NewListCmd(), url(head.UploadID), "--trust-manifest-key", both, "--region", testRegion)
		require.NoError(t, err, out)
		assert.NotContains(t, out, "WARNING: a manifest shown is not trusted")
	})
	t.Run("trusting one key isn't trusting the change", func(t *testing.T) {
		for _, k := range []string{k1, k2} {
			out, err := runOut(t, NewVerifyCmd(), url(head.UploadID), "--deep", "--trust-manifest-key", k, "--region", testRegion)
			require.Error(t, err, out)
			assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
		}
	})

	// The next sync, with data, builds on it under K2.
	touchFile(t, src, "c.txt", "cargoship-test 2300 rotation c\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k2, "--encrypt-manifest", "--track-deletes", "--trust-manifest-key", k1))
	vs = encryptedVersions(t, e, prefix)
	require.Len(t, vs, 3)
	require.Equal(t, head.UploadID, vs[2].PreviousManifestID)
	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), url(vs[2].UploadID), dest, "--all", "--trust-manifest-key", both, "--region", testRegion)
	require.NoError(t, err, out)
	assert.FileExists(t, filepath.Join(dest, "a.txt"))
	assert.FileExists(t, filepath.Join(dest, "c.txt"))
	assert.NoFileExists(t, filepath.Join(dest, "b.txt"))

	t.Run("a rotation by a full version", func(t *testing.T) {
		k3 := e.newKey(t)
		require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k3, "--encrypt-manifest", "--force"))
		vs := encryptedVersions(t, e, prefix)
		require.Len(t, vs, 4)
		full := vs[3]
		require.Empty(t, full.PreviousManifestID, "a full version builds on none")
		assert.Equal(t, map[string]string{"a.txt": "cargoship-test 2300 rotation a\n", "c.txt": "cargoship-test 2300 rotation c\n"},
			restoredTree(t, e, prefix, full.UploadID))
		out, err := runOut(t, NewVerifyCmd(), url(full.UploadID), "--deep", "--region", testRegion)
		require.NoError(t, err, out)
		assert.Contains(t, out, "Deep verification PASS")
	})
}
