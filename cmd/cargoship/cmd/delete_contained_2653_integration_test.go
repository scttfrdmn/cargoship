//go:build integration

package cmd

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// plantKey2653 stores m in place of its upload's manifest, as anyone who may
// PutObject in the bucket can, with its first data object's key changed to
// at, an object of the bucket under the prefix that no manifest names:
// with no SSE requested, so outside KMS.
func (e *uploadEmulator) plantKey2653(t *testing.T, m *manifest.Manifest, at string) {
	t.Helper()
	if len(m.Chunks) > 0 {
		m.Chunks[0].S3Key = at
		for i := range m.Files {
			if m.Files[i].ChunkID == m.Chunks[0].ID {
				m.Files[i].S3Key = at
			}
		}
	} else {
		m.Files[0].S3Key = at
	}
	body, err := m.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(m.Prefix, m.UploadID, manifest.ManifestFileNameGZ)), Body: bytes.NewReader(body)})
	require.NoError(t, err)
}

// TestDelete_DeletesOnlyTheUploadsOwnObjects pins #2653: delete removed the
// keys the upload's manifest names wherever they are, so a manifest planted
// by anyone who may PutObject, naming p/notes/keep.txt, an object no
// manifest names, had the operator's delete remove it, exit 0. Delete now
// deletes only what is in the upload's own roots, and names what it leaves.
func TestDelete_DeletesOnlyTheUploadsOwnObjects(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "contained2653"
	require.NoError(t, e.sync(t, writeSourceTree(t, map[string]string{"a.txt": "aaaa", "b.txt": "bbbb"}), prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 1)
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, vs[0].UploadID)
	require.NoError(t, err)
	keep := prefix + "/notes/keep.txt"
	e.putObject(t, keep, "not cargoship's")
	e.plantKey2653(t, m, "notes/keep.txt")
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + m.UploadID

	for _, args := range [][]string{{"--dry-run"}, {"--yes"}} {
		out, err := runOut(t, NewDeleteCmd(), append([]string{url, "--region", testRegion}, args...)...)
		t.Log(out)
		require.NoError(t, err, "%v:\n%s", args, out)
		assert.Contains(t, out, "Not deleted:", "%v", args)
		assert.Contains(t, out, "s3://"+e.bucket+"/"+keep, "%v: it names what it leaves", args)
		assert.Contains(t, e.keys(t, prefix), keep, "%v: an object outside the upload is kept", args)
	}
	assert.Empty(t, e.keys(t, prefix+"/uploads/"+m.UploadID), "the upload's own objects are deleted")
}

// TestDelete_RefusesAPlantedManifestOfDataUnderAKey pins #2653's guard: the
// manifest delete reads was trusted however it was stored. One of an upload
// under a KMS key, stored again outside KMS by anyone who may PutObject, is
// refused now, as every read refuses it, exit 1, with nothing deleted, and
// --trust-plaintext-manifest deletes the upload anyway, as readers read it
// with that flag; what it names outside the upload's roots is still kept.
func TestDelete_RefusesAPlantedManifestOfDataUnderAKey(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "contained2653-kms"
	key := e.newKey(t)
	src := t.TempDir()
	for i := range 4 {
		buf := make([]byte, 4096)
		_, err := rand.Read(buf)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("f%03d.dat", i)), buf, 0o600))
	}
	out, err := e.upload(t, src, prefix, "--direct-upload=false", "--shard-count", "2", "--kms-key-id", key)
	require.NoError(t, err, out)
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	m := ms[0]
	keep := prefix + "/notes/keep.txt"
	e.putObject(t, keep, "not cargoship's")
	e.plantKey2653(t, m, "notes/keep.txt")
	before := e.keys(t, prefix)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + m.UploadID

	for _, args := range [][]string{{"--dry-run"}, {"--yes"}} {
		out, err := runOut(t, NewDeleteCmd(), append([]string{url, "--region", testRegion}, args...)...)
		t.Log(out)
		require.Error(t, err, "%v: the manifest isn't stored under its data's key:\n%s", args, out)
		assert.ErrorIs(t, err, manifest.ErrManifestDowngrade, "%v", args)
		assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
		assert.ErrorContains(t, err, "refusing to delete upload "+m.UploadID+", so nothing was deleted")
		assert.Equal(t, before, e.keys(t, prefix), "%v: nothing deleted", args)
	}

	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes", "--trust-plaintext-manifest")
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, e.keys(t, prefix), keep, "an object outside the upload is kept")
	assert.Empty(t, e.keys(t, prefix+"/uploads/"+m.UploadID), "the upload's own objects are deleted")
}

// TestDelete_KeepsWhatAnotherUploadsRootHolds: of the objects a manifest
// names under the dataset's uploads/ folder, outside the upload's own root,
// delete takes only those of a version prune deleted, in a root that holds
// no manifest (#2653). A planted manifest naming the manifest of another
// upload of the prefix had delete remove it, and that upload could no
// longer be read; one naming an object of the folder in no upload's root
// had delete remove that.
func TestDelete_KeepsWhatAnotherUploadsRootHolds(t *testing.T) {
	for _, tc := range []struct {
		name string
		// at is the key the planted manifest names, relative to the
		// prefix, given the other upload's ID.
		at   func(other string) string
		says string
	}{
		{"another upload's manifest", func(other string) string {
			return manifest.UploadKey("", other, manifest.ManifestFileNameGZ)
		}, "in the uploads/<id>/ of another upload whose manifest is stored there"},
		{"an object in no upload's root", func(string) string { return "uploads/notes.txt" },
			"outside this upload's uploads/<id>/ and its dataset's uploads/ folder"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			const prefix = "held2653"
			known := uploadIDs(e.keys(t, prefix), prefix)
			out, err := e.upload(t, writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2653 a\n"}), prefix)
			require.NoError(t, err, out)
			target := e.newUploadID(t, prefix, known...)
			known = append(known, target)
			out, err = e.upload(t, writeSourceTree(t, map[string]string{"b.txt": "cargoship-test 2653 b\n"}), prefix)
			require.NoError(t, err, out)
			other := e.newUploadID(t, prefix, known...)
			at := tc.at(other)
			full := prefix + "/" + at
			if !slices.Contains(e.keys(t, prefix), full) {
				e.putObject(t, full, "cargoship-test 2653 not the target's\n")
			}
			m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, target)
			require.NoError(t, err)
			e.plantKey2653(t, m, at)
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + target

			for _, args := range [][]string{{"--dry-run"}, {"--yes"}} {
				out, err := runOut(t, NewDeleteCmd(), append([]string{url, "--region", testRegion}, args...)...)
				t.Log(out)
				require.NoError(t, err, "%v:\n%s", args, out)
				assert.Contains(t, out, tc.says, "%v", args)
				assert.Contains(t, out, "- s3://"+e.bucket+"/"+full, "%v: it names what it leaves", args)
				assert.Contains(t, e.keys(t, prefix), full, "%v: kept", args)
			}
			assert.Empty(t, e.keys(t, prefix+"/uploads/"+target), "the upload's own objects are deleted")
			out, err = runOut(t, NewRestoreCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+other, t.TempDir(), "--all",
				"--region", testRegion)
			require.NoError(t, err, "the other upload is whole:\n%s", out)
		})
	}
}

// TestDelete_TrustsAChangeOfKeyItIsToldTo: --trust-manifest-key reaches the
// judgment of the manifest delete reads (#2653), as it reaches a read's. A
// version built on one sealed under another key than its own data's is
// refused without it, exit 1, with nothing deleted, and deleted with both
// keys trusted.
func TestDelete_TrustsAChangeOfKeyItIsToldTo(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "rekeyed2653"
	k1, k2 := e.newKey(t), e.newKey(t)
	store := func(name string, args ...string) string {
		t.Helper()
		known := uploadIDs(e.keys(t, prefix), prefix)
		src := writeSourceTree(t, map[string]string{name: "cargoship-test 2653 rekeyed " + name + "\n"})
		out, err := e.upload(t, src, prefix, append([]string{"--direct-upload=false", "--shard-count", "4",
			"--kms-key-id", k1}, args...)...)
		require.NoError(t, err, out)
		return e.newUploadID(t, prefix, known...)
	}
	parent := store("a.txt", "--encrypt-manifest")
	pm, _, err := manifest.DownloadFromS3WithOptions(ctx, e.s3, e.kms, e.bucket, prefix, parent, manifest.DownloadOptions{})
	require.NoError(t, err)
	e.sealUnder(t, pm, k2)
	child := store("b.txt")
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, child)
	require.NoError(t, err)
	m.PreviousManifestID, m.DatasetID, m.VersionOrdinal = parent, pm.DatasetID, pm.VersionOrdinal+1
	require.NoError(t, m.UploadToS3(ctx, e.s3, true), "stored again under k1, as its content records")
	before := e.keys(t, prefix)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + child

	for _, args := range [][]string{{"--dry-run"}, {"--yes"}} {
		out, err := runOut(t, NewDeleteCmd(), append([]string{url, "--region", testRegion}, args...)...)
		t.Log(out)
		require.Error(t, err, "%v: a change of key no flag trusts:\n%s", args, out)
		assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted, "%v", args)
		assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
		assert.ErrorContains(t, err, "--trust-manifest-key", "%v", args)
		assert.Equal(t, before, e.keys(t, prefix), "%v: nothing deleted", args)
	}

	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes", "--allow-dropping-files",
		"--trust-manifest-key", k1, "--trust-manifest-key", k2)
	t.Log(out)
	require.NoError(t, err, "both keys trusted:\n%s", out)
	assert.Empty(t, e.keys(t, prefix+"/uploads/"+child), "the upload is deleted")
}
