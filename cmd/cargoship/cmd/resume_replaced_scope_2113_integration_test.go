//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"os"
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

// TestResume_ADroppedFileIsDeletedOnlyAtTheUploadsOwnKey pins #2113 end to
// end. A direct upload is interrupted once it stored a.txt and b.txt, and
// a.txt is deleted from the source before `cargoship resume`. The resume
// leaves a.txt out of the manifest and, once the manifest is stored, deletes
// the object a.txt's entry in the partial manifest records (#1959), at that
// key as written. An entry recording another upload's file had that file
// deleted, and one recording the key of the upload's final manifest had the
// manifest the resume had just stored deleted, so the upload couldn't be
// restored. The object is deleted only when it is a file under the upload's
// own uploads/<id>/files/ now. Any other is kept and named. #3167: a state
// that records a prefix that isn't canonical, as x//y or x/.., is refused
// before the resume stores or deletes anything (noncanonical). #3168: a
// partial manifest that records a.txt at a key that isn't a file under
// uploads/<id>/files/, as its own final manifest's key, is refused as the
// format floor refuses what a release before v0.58.0 wrote, before the
// resume stores or deletes anything (recorded).
func TestResume_ADroppedFileIsDeletedOnlyAtTheUploadsOwnKey(t *testing.T) {
	const other = "20261201-0000000000002113"
	for _, tc := range []struct {
		name   string
		prefix string
		// key is where the partial manifest records a.txt; stored is
		// whether an object is there.
		key    func(prefix, id string) string
		stored bool
		// kept is whether the resume keeps a.txt's copy, of one it isn't
		// refused.
		kept bool
		// noncanonical is whether the state records a prefix that isn't
		// canonical, which refuses the resume (#3167).
		noncanonical bool
		// recorded is whether the partial manifest records a.txt at a
		// key D1 refuses (#3168).
		recorded bool
	}{
		{name: "the upload's own key", prefix: "p", stored: true,
			key: func(prefix, id string) string { return manifest.UploadKey(prefix, id, "files/a.txt") }},
		{name: "another upload's file", prefix: "p", stored: true, kept: true,
			key: func(prefix, _ string) string { return manifest.UploadKey(prefix, other, "files/a.txt") }},
		{name: "the upload's own final manifest", prefix: "p", recorded: true,
			key: func(prefix, id string) string { return manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ) }},
		{name: "a state under a prefix with an empty segment", prefix: "x//y", stored: true, noncanonical: true,
			key: func(prefix, id string) string { return manifest.UploadKey(prefix, id, "files/a.txt") }},
		{name: "a state under a prefix that cleans to the bucket root", prefix: "x/..", stored: true, noncanonical: true,
			key: func(prefix, id string) string { return manifest.UploadKey(prefix, id, "files/a.txt") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := writeSourceTree(t, files2052)
			id := fmt.Sprintf("20261209-%016x", time.Now().UnixNano())
			key := tc.key(tc.prefix, id)
			e.interruptedWithKeys(t, src, tc.prefix, id, map[string]string{
				"a.txt": key, "b.txt": manifest.UploadKey(tc.prefix, id, "files/b.txt")}, tc.stored)
			require.NoError(t, os.Remove(filepath.Join(src, "a.txt")))

			var out string
			var err error
			stderr := captureStderr(t, func() { out, err = runResumeCmd(t, id) })
			t.Log(stderr)
			if tc.noncanonical {
				require.Error(t, err, out)
				assert.Contains(t, err.Error(), "refusing to resume upload "+id+": its local resume state records the prefix "+
					fmt.Sprintf("%q", tc.prefix)+", which isn't canonical")
				assert.True(t, e.holds(t, key), "%s stays", key)
				_, rerr := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, tc.prefix, id)
				assert.True(t, manifest.IsNotFound(rerr), "no final manifest is stored: %v", rerr)
				return
			}
			if tc.recorded {
				require.Error(t, err, out)
				assert.Contains(t, err.Error(), fmt.Sprintf("files[0].s3_key %q is not a chunk key", key))
				assert.Contains(t, err.Error(), "the manifest is refused (#3168)")
				assert.True(t, e.holds(t, manifest.UploadKey(tc.prefix, id, "files/b.txt")), "b.txt's copy stays")
				_, rerr := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, tc.prefix, id)
				assert.True(t, manifest.IsNotFound(rerr), "no final manifest is stored: %v", rerr)
				return
			}
			require.NoError(t, err, out)
			m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, tc.prefix, id)
			require.NoError(t, err, "the upload's final manifest is stored")
			require.Len(t, m.Files, 1)
			assert.Equal(t, manifest.UploadKey(tc.prefix, id, "files/b.txt"), m.Files[0].S3Key)
			assert.Equal(t, map[string]string{"b.txt": files2052["b.txt"]}, restoredTree(t, e, tc.prefix, id),
				"the upload restores")
			if !tc.kept {
				assert.False(t, e.holds(t, key), "the resume deletes %s, a.txt's copy", key)
				assert.NotContains(t, stderr, "Kept")
				return
			}
			if tc.stored {
				assert.True(t, e.holds(t, key), "the resume keeps %s, which isn't the upload's own", key)
			}
			assert.Contains(t, stderr, "⚠️  Kept s3://"+e.bucket+"/"+key+", the stored copy of ")
		})
	}
}

// interruptedWithKeys lays out a direct upload of src under prefix,
// interrupted once it stored the files of files2052 that keys names, each at
// the key keys gives it: a local resume state, and a partial manifest that
// records each there. Each is stored at its key too, but for a.txt when
// storedA is false.
func (e *uploadEmulator) interruptedWithKeys(t *testing.T, src, prefix, id string, keys map[string]string, storedA bool) {
	t.Helper()
	e.saveInterruptedState(t, src, prefix, id, resume.TransferModeDirect)
	b, err := manifest.NewBuilder(id, src, e.bucket, prefix, testRegion)
	require.NoError(t, err)
	b.SetShardCount(4) // as the run's pipeline sets it
	for _, name := range []string{"a.txt", "b.txt"} {
		key, ok := keys[name]
		if !ok {
			continue
		}
		p := filepath.Join(src, name)
		info, err := os.Stat(p)
		require.NoError(t, err)
		if name != "a.txt" || storedA {
			e.putKey(t, key, files2052[name])
		}
		b.AddFile(manifest.FileEntry{Path: p, Size: info.Size(), ModTime: info.ModTime()})
		b.RecordDirect(p, manifest.DirectFileRecord{S3Key: key, Size: info.Size(), ModTime: info.ModTime(), Mode: 0o600})
	}
	data, err := b.Build().ToJSONCompressed()
	require.NoError(t, err)
	e.storeUnder(t, prefix, id, manifest.PartialManifestFileNameGZ, data)
}

// putKey stores body at key.
func (e *uploadEmulator) putKey(t *testing.T, key, body string) {
	t.Helper()
	_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
		Body: bytes.NewReader([]byte(body))})
	require.NoError(t, err)
}

// holds reports whether an object is stored at key.
func (e *uploadEmulator) holds(t *testing.T, key string) bool {
	t.Helper()
	_, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	if manifest.IsNotFound(err) {
		return false
	}
	require.NoError(t, err)
	return true
}
