//go:build integration

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// copiedUploadID is the ID the tests copy an upload to (#1426).
const copiedUploadID = "20261203-c0b1ed00"

// copyUploadAs copies every object of upload id under prefix to upload newID,
// as an operator duplicating an upload in place would, and returns the copy's
// URL. The copied manifest still records id.
func (e *uploadEmulator) copyUploadAs(t *testing.T, prefix, id, newID string) string {
	t.Helper()
	from := prefix + "/uploads/" + id + "/"
	for _, k := range e.keys(t, prefix) {
		rest, ok := strings.CutPrefix(k, from)
		if !ok {
			continue
		}
		_, err := e.s3.CopyObject(context.Background(), &s3.CopyObjectInput{
			Bucket:     aws.String(e.bucket),
			CopySource: aws.String(e.bucket + "/" + k),
			Key:        aws.String(prefix + "/uploads/" + newID + "/" + rest),
		})
		require.NoError(t, err)
	}
	return "s3://" + e.bucket + "/" + prefix + "/uploads/" + newID
}

// deleteKeys deletes keys from the emulator bucket.
func (e *uploadEmulator) deleteKeys(t *testing.T, keys ...string) {
	t.Helper()
	for _, k := range keys {
		_, err := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err)
	}
}

// dataKeysOf returns the keys under prefix that are not a final manifest.
func dataKeysOf(keys []string) []string {
	var out []string
	for _, k := range keys {
		if !isFinalManifestName(k[strings.LastIndex(k, "/")+1:]) {
			out = append(out, k)
		}
	}
	return out
}

// TestCopiedUpload_ReadersRefuseAnotherUploadsManifest pins #1426. An upload
// copied to a new ID under the same prefix (uploads/A/ to uploads/B/) has a
// manifest that still records A, and every key it names is under uploads/A/.
// Read through B, verify --deep passed after B's own data was deleted, and
// delete B --yes deleted A's chunks and exited 0. Every reader that loads an
// upload by its URL now refuses a manifest that records another upload ID,
// naming both, with exit 1.
func TestCopiedUpload_ReadersRefuseAnotherUploadsManifest(t *testing.T) {
	e := newUploadEmulator(t)
	a, _ := e.uploadChunked(t, "p")
	urlB := e.copyUploadAs(t, "p", a.UploadID, copiedUploadID)
	// The copy's data is gone; only its manifest, which records A, is left.
	e.deleteKeys(t, dataKeysOf(e.keys(t, "p/uploads/"+copiedUploadID))...)
	keysA := e.keys(t, "p/uploads/"+a.UploadID)
	require.NotEmpty(t, dataKeysOf(keysA))

	refused := func(t *testing.T, c *cobra.Command, args ...string) {
		t.Helper()
		out, err := runOut(t, c, append(args, "--region", testRegion)...)
		require.Error(t, err, "a manifest recording another upload ID was read as the copy:\n%s", out)
		assert.Equal(t, 1, ExitCode(err), err.Error())
		assert.Contains(t, err.Error(), a.UploadID)
		assert.Contains(t, err.Error(), copiedUploadID)
		assert.ElementsMatch(t, keysA, e.keys(t, "p/uploads/"+a.UploadID), "the original's objects must be untouched")
	}
	for _, c := range []struct {
		name string
		cmd  *cobra.Command
		args []string
	}{
		{"verify", NewVerifyCmd(), []string{urlB}},
		{"verify --deep", NewVerifyCmd(), []string{urlB, "--deep"}},
		{"restore", NewRestoreCmd(), []string{urlB, t.TempDir(), "--all"}},
		{"download", NewDownloadCmd(), []string{urlB, t.TempDir()}},
		{"info", NewInfoCmd(), []string{urlB}},
		{"list", NewListCmd(), []string{urlB}},
	} {
		t.Run(c.name, func(t *testing.T) { refused(t, c.cmd, c.args...) })
	}

	// The shared loader browse reads its manifest through, before the TUI.
	t.Run("browse loader", func(t *testing.T) {
		s3c, kmsc, err := datasetClients(context.Background(), testRegion, e.bucket)
		require.NoError(t, err)
		_, _, err = resolveEffectiveManifest(context.Background(), s3c, kmsc, e.bucket, "p", copiedUploadID, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), a.UploadID)
		assert.Contains(t, err.Error(), copiedUploadID)
	})

	// dataset: the copy is not a second version of A's dataset, and prune
	// will not plan against it.
	t.Run("dataset", func(t *testing.T) {
		out, err := runOut(t, NewDatasetCmd(), "versions", "s3://"+e.bucket+"/p", "--dataset-id", a.UploadID, "--region", testRegion)
		require.NoError(t, err, out)
		assert.Contains(t, out, "1 version(s)", "the copy was counted as a version of A's dataset:\n%s", out)
		out, err = runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/p", "--dataset-id", a.UploadID, "--keep-last", "1",
			"--dry-run", "--region", testRegion)
		require.Error(t, err, "prune planned against the copy:\n%s", out)
		assert.Contains(t, err.Error(), copiedUploadID)
	})

	// delete runs last: before the fix it removed A's chunks.
	t.Run("delete --dry-run", func(t *testing.T) { refused(t, NewDeleteCmd(), urlB, "--dry-run") })
	t.Run("delete", func(t *testing.T) { refused(t, NewDeleteCmd(), urlB, "--yes") })
}

// TestCopiedUpload_AllowRelocatedReadsTheCopysOwnObjects pins the explicit
// path of #1426: with --allow-relocated, the copy's keys under uploads/A/ are
// re-rooted at uploads/B/, so it reads, verifies and deletes its own objects
// and never the original's.
func TestCopiedUpload_AllowRelocatedReadsTheCopysOwnObjects(t *testing.T) {
	e := newUploadEmulator(t)
	a, urlA := e.uploadChunked(t, "p")
	urlB := e.copyUploadAs(t, "p", a.UploadID, copiedUploadID)
	keysA := e.keys(t, "p/uploads/"+a.UploadID)

	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), urlB, dest, "--all", "--allow-relocated", "--region", testRegion)
	require.NoError(t, err, out)
	got, err := os.ReadFile(filepath.Join(dest, "a.txt"))
	require.NoError(t, err, out)
	assert.Equal(t, "cargoship-test 1310 output a\n", string(got))

	for _, args := range [][]string{{urlB}, {urlB, "--deep"}} {
		out, err = runOut(t, NewVerifyCmd(), append(args, "--allow-relocated", "--region", testRegion)...)
		require.NoError(t, err, out)
	}
	for _, c := range []func() *cobra.Command{NewInfoCmd, NewListCmd} {
		out, err = runOut(t, c(), urlB, "--allow-relocated", "--region", testRegion)
		require.NoError(t, err, out)
	}
	out, err = runOut(t, NewDownloadCmd(), urlB, t.TempDir(), "--allow-relocated", "--region", testRegion)
	require.NoError(t, err, out)

	// verify --deep reads the copy's objects: with them gone it fails, though
	// the original's are intact.
	dataB := dataKeysOf(e.keys(t, "p/uploads/"+copiedUploadID))
	require.NotEmpty(t, dataB)
	e.deleteKeys(t, dataB[0])
	out, err = runOut(t, NewVerifyCmd(), urlB, "--deep", "--allow-relocated", "--region", testRegion)
	require.Error(t, err, "verify --deep read the original's objects:\n%s", out)

	// delete removes the copy's objects and manifest, and only those.
	out, err = runOut(t, NewDeleteCmd(), urlB, "--yes", "--allow-relocated", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Empty(t, e.keys(t, "p/uploads/"+copiedUploadID), out)
	assert.ElementsMatch(t, keysA, e.keys(t, "p/uploads/"+a.UploadID), "the original's objects must be untouched")
	out, err = runOut(t, NewVerifyCmd(), urlA, "--deep", "--region", testRegion)
	require.NoError(t, err, out)
}

// TestDeleteGuard_ExcludesTheRequestedUpload pins the guard half of #1426:
// the guard excluded the manifest's recorded upload ID, not the one being
// deleted, so for a copy it never saw that the original names the objects the
// delete removes. A copy of an upload whose objects are not under its
// uploads/<id>/ (a legacy direct upload, which re-rooting leaves alone) is
// refused even with --allow-relocated: the original still reads them.
func TestDeleteGuard_ExcludesTheRequestedUpload(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const idA = "20261203-a0a0a0a0"
	a := &manifest.Manifest{
		Version: manifest.ManifestVersion, UploadID: idA, Bucket: e.bucket, Prefix: "p",
		TotalFiles: 1, TotalBytes: 5,
		Files: []manifest.FileEntry{{Path: "data.bin", Size: 5, S3Key: "p/data.bin", ObjectETag: "e", Mode: new(uint32(0o644))}},
	}
	require.NoError(t, a.UploadToS3(ctx, e.s3, true))
	_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String("p/data.bin"), Body: strings.NewReader("hello")})
	require.NoError(t, err)
	urlB := e.copyUploadAs(t, "p", idA, copiedUploadID)

	// #2653: an object outside every upload's root refuses the delete
	// first; --allow-outside-objects takes it only past the guard.
	out, err := runOut(t, NewDeleteCmd(), urlB, "--yes", "--allow-relocated", "--region", testRegion)
	require.Error(t, err, "the copy's delete removed the original's object:\n%s", out)
	assert.Contains(t, err.Error(), "- s3://"+e.bucket+"/p/data.bin")
	assert.Contains(t, e.keys(t, "p"), "p/data.bin")
	out, err = runOut(t, NewDeleteCmd(), urlB, "--yes", "--allow-relocated", "--allow-outside-objects", "--region", testRegion)
	require.Error(t, err, "the copy's delete removed the original's object:\n%s", out)
	assert.Contains(t, err.Error(), idA, "the original must be named as the upload that still needs the object")
	assert.Contains(t, e.keys(t, "p"), "p/data.bin")
}
