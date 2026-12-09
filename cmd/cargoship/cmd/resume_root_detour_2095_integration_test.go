//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResume_ADirectUploadAtARootDetourStoredBeforeTheFix pins the #2107
// review's Medium. upload, sync, create upload and migrate refuse a prefix
// that cleans to the bucket root, such as x/.., but `cargoship resume <id>`
// still finishes an upload started there, from its local state. v0.51.1's
// direct uploader path.Join-ed the prefix, so it stored each file at the
// bucket root's uploads/<id>/files/…, and recorded that key, while its
// manifests are under x/../uploads/<id>/. The resume took the recorded key
// for the file's (#2052) and skipped the file, but the readers scope it under
// the prefix as typed, as they must for a prefix that cleans to the root
// (manifest.cleanedPrefix): the resume reported success, and restore and
// verify --deep failed on every file the first run stored. The resume sends
// such a file again, at its key under the prefix as typed, so the upload
// restores whole. The first run's copy stays at the bucket root, which
// delete, reading the manifest, doesn't remove (docs/guides/resuming.md says
// how to remove it).
func TestResume_ADirectUploadAtARootDetourStoredBeforeTheFix(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "x/.."
	src := writeSourceTree(t, files2052)
	id, stored := e.interruptedAtARootDetour(t, src, prefix)

	out, err := runResumeCmd(t, id)
	require.NoError(t, err, "resume <id> still finishes an upload at a prefix that cleans to the root:\n%s", out)

	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	require.Len(t, m.Files, len(files2052))
	for _, f := range m.Files {
		assert.Equal(t, manifest.UploadKey(prefix, id, "files/"+filepath.Base(f.Path)), f.S3Key,
			"%s is recorded at its key under the prefix as typed", f.Path)
	}
	assert.Equal(t, snapshotTree(t, src), restoredTree(t, e, prefix, id), "the upload restores whole")
	out, err = runOut(t, NewVerifyCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, "--region", testRegion, "--deep")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Deep verification PASS")

	out, err = runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, "--region", testRegion, "--yes")
	require.NoError(t, err, out)
	assert.Empty(t, e.keys(t, prefix+"/uploads/"+id), "delete removes the upload:\n%s", out)
	assert.Equal(t, []string{stored}, e.keys(t, "uploads/"+id), "and leaves the first run's copy at the bucket root")
}

// TestDelete_ADirectUploadAtARootDetourStoredBeforeTheFix is the Upgrading
// note's other path for such an upload, from a host with no local state for
// it: delete the interrupted upload, and upload the source again to the
// prefix meant. delete removes what is under x/../uploads/<id>/, and leaves
// the file v0.51.1 stored at the bucket root's uploads/<id>/files/, which
// it reads under the prefix as typed.
func TestDelete_ADirectUploadAtARootDetourStoredBeforeTheFix(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "x/.."
	src := writeSourceTree(t, files2052)
	id, stored := e.interruptedAtARootDetour(t, src, prefix)
	require.NoError(t, resume.DeleteState(id)) // another host's
	staleListing(t, nil)                         // a partial manifest saved long ago

	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	require.NoError(t, err, out)
	assert.Empty(t, e.keys(t, prefix+"/uploads/"+id), "delete removes the upload:\n%s", out)
	assert.Equal(t, []string{stored}, e.keys(t, "uploads/"+id), "and leaves the first run's copy at the bucket root")
}

// interruptedAtARootDetour lays out a direct upload of src under prefix,
// one that cleans to the bucket root, as v0.51.1 left it when interrupted
// once it stored a.txt: a local resume state, a.txt at the key v0.51.1's
// buildS3Key gave it, path.Join-ed, and a partial manifest that records it
// there. It returns the upload's ID and that key.
func (e *uploadEmulator) interruptedAtARootDetour(t *testing.T, src, prefix string) (id, stored string) {
	t.Helper()
	id = fmt.Sprintf("20261208-%016x", time.Now().UnixNano())
	e.saveInterruptedState(t, src, prefix, id, resume.TransferModeDirect)
	a := filepath.Join(src, "a.txt")
	info, err := os.Stat(a)
	require.NoError(t, err)
	stored = path.Join(prefix, "uploads", id, "files", "a.txt")
	require.Equal(t, "uploads/"+id+"/files/a.txt", stored)
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(stored), Body: bytes.NewReader([]byte(files2052["a.txt"]))})
	require.NoError(t, err)
	b, err := manifest.NewBuilder(id, src, e.bucket, prefix, testRegion)
	require.NoError(t, err)
	b.SetShardCount(4) // as the run's pipeline sets it
	b.AddFile(manifest.FileEntry{Path: a, Size: info.Size(), ModTime: info.ModTime()})
	b.RecordDirect(a, manifest.DirectFileRecord{S3Key: stored, Size: info.Size(), ModTime: info.ModTime(), Mode: 0o600})
	data, err := b.Build().ToJSONCompressed()
	require.NoError(t, err)
	e.storeUnder(t, prefix, id, manifest.PartialManifestFileNameGZ, data)
	return id, stored
}
