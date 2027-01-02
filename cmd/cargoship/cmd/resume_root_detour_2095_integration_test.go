//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestDelete_ADirectUploadAtARootDetourStoredBeforeTheFix is the Upgrading
// note's other path for such an upload, from a host with no local state for
// it: delete the interrupted upload, and upload the source again to the
// prefix meant. #3168: its partial manifest records the prefix x/.., which
// isn't canonical, so it is refused as the format floor refuses what a
// release before v0.58.0 wrote, and delete refuses, deleting nothing, and
// names --allow-unreadable. With it, delete removes what is under
// x/../uploads/<id>/, and leaves the file v0.51.1 stored at the bucket
// root's uploads/<id>/files/.
func TestDelete_ADirectUploadAtARootDetourStoredBeforeTheFix(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "x/.."
	src := writeSourceTree(t, files2052)
	id, stored := e.interruptedAtARootDetour(t, src, prefix)
	require.NoError(t, resume.DeleteState(id)) // another host's
	staleListing(t, nil)                       // a partial manifest saved long ago

	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
	all := func() []string { return slices.Concat(e.keys(t, prefix), e.keys(t, "uploads")) }
	before := all()
	require.NotEmpty(t, before)
	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	require.Error(t, err, out)
	assert.ErrorContains(t, err, `prefix "x/.." is not its canonical spelling "", the one form a release since v0.58.0 `+
		"records there, so the manifest is refused (#3168)")
	assert.ErrorContains(t, err, "--allow-unreadable")
	assert.Equal(t, before, all(), "delete deletes nothing:\n%s", out)

	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes", "--allow-unreadable")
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
	id, keys := e.interruptedAtARootDetourWith(t, src, prefix, "a.txt")
	return id, keys[0]
}

// interruptedAtARootDetourWith is interruptedAtARootDetour for a run
// interrupted once it stored names, files of files2052, each at the key
// v0.51.1 gave it, which it returns in the order of names.
func (e *uploadEmulator) interruptedAtARootDetourWith(t *testing.T, src, prefix string, names ...string) (id string, stored []string) {
	t.Helper()
	id = fmt.Sprintf("20261208-%016x", time.Now().UnixNano())
	e.saveInterruptedState(t, src, prefix, id, resume.TransferModeDirect)
	b, err := manifest.NewBuilder(id, src, e.bucket, prefix, testRegion)
	require.NoError(t, err)
	b.SetShardCount(4) // as the run's pipeline sets it
	for _, name := range names {
		p := filepath.Join(src, name)
		info, err := os.Stat(p)
		require.NoError(t, err)
		key := path.Join(prefix, "uploads", id, "files", name)
		require.Equal(t, "uploads/"+id+"/files/"+name, key)
		_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(key), Body: bytes.NewReader([]byte(files2052[name]))})
		require.NoError(t, err)
		b.AddFile(manifest.FileEntry{Path: p, Size: info.Size(), ModTime: info.ModTime()})
		b.RecordDirect(p, manifest.DirectFileRecord{S3Key: key, Size: info.Size(), ModTime: info.ModTime(), Mode: 0o600})
		stored = append(stored, key)
	}
	data, err := b.Build().ToJSONCompressed()
	require.NoError(t, err)
	e.storeUnder(t, prefix, id, manifest.PartialManifestFileNameGZ, data)
	return id, stored
}
