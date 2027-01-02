//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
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
	require.NoError(t, resume.DeleteStateNoting(id, resume.NotesTo(io.Discard))) // another host's
	staleListing(t, nil)                                                         // a partial manifest saved long ago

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
		b.RecordDirect(p, manifest.DirectFileRecord{S3Key: key, Size: info.Size(), ModTime: info.ModTime(), Mode: 0o600, ETag: "e"})
		stored = append(stored, key)
	}
	data, err := b.Build().ToJSONCompressed()
	require.NoError(t, err)
	e.storeUnder(t, prefix, id, manifest.PartialManifestFileNameGZ, data)
	return id, stored
}
