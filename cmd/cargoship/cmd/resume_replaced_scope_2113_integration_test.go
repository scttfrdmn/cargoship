//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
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
// own uploads/<id>/files/ now, or under the files/ root a direct upload
// before #2052 stored it in under the prefix path.Join cleaned (#2095), the
// bucket root's for a prefix that cleans to it (#2107), when no upload's
// manifest is stored in that root. Any other is kept and named. #2381: a
// manifest of this upload's ID in that root is its manifest under another
// spelling of the prefix, so the resume is refused before it stores or
// deletes anything. The keep of a file in such a root is reached now only
// when S3 denies the listing of that spelling (refuseOtherSpelling), which
// #2381 review round 2 drives (deny).
func TestResume_ADroppedFileIsDeletedOnlyAtTheUploadsOwnKey(t *testing.T) {
	const other = "20261201-0000000000002113"
	for _, tc := range []struct {
		name   string
		prefix string
		// key is where the partial manifest records a.txt; stored is
		// whether an object is there.
		key    func(prefix, id string) string
		stored bool
		// beside is an object stored in a.txt's root besides.
		beside func(prefix, id string) string
		// kept is whether the resume keeps a.txt's copy, of one it isn't
		// refused.
		kept bool
		// refused is the root, under another spelling of the prefix, where
		// beside is this upload ID's manifest, which refuses the resume
		// (#2381).
		refused string
		// deny is whether S3 denies the listings of the other spellings'
		// manifests, so the resume isn't refused, and keeps a.txt's copy.
		deny bool
	}{
		{name: "the upload's own key", prefix: "p", stored: true,
			key: func(prefix, id string) string { return manifest.UploadKey(prefix, id, "files/a.txt") }},
		{name: "under the prefix cleaned, as stored before #2052", prefix: "x//y", stored: true,
			key: func(prefix, id string) string { return path.Join(prefix, "uploads", id, "files", "a.txt") }},
		{name: "at the bucket root, under a root detour, as stored before #2052", prefix: "x/..", stored: true,
			key: func(prefix, id string) string { return path.Join(prefix, "uploads", id, "files", "a.txt") }},

		{name: "another upload's file", prefix: "p", stored: true, kept: true,
			key: func(prefix, _ string) string { return manifest.UploadKey(prefix, other, "files/a.txt") }},
		{name: "the upload's own final manifest", prefix: "p", kept: true,
			key: func(prefix, id string) string { return manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ) }},
		{name: "under the prefix cleaned, in the root of an upload stored there", prefix: "x//y", stored: true,
			key: func(prefix, id string) string { return path.Join(prefix, "uploads", id, "files", "a.txt") },
			beside: func(prefix, id string) string {
				return path.Join(prefix, "uploads", id, manifest.ManifestFileNameGZ)
			}, refused: "x/y"},
		{name: "at the bucket root, under a root detour, in the root of a bucket-root upload", prefix: "x/..", stored: true,
			key: func(prefix, id string) string { return path.Join(prefix, "uploads", id, "files", "a.txt") },
			beside: func(prefix, id string) string {
				return path.Join(prefix, "uploads", id, manifest.ManifestFileNameGZ)
			}, refused: ""},
		{name: "under the prefix cleaned, in the root of an upload stored there, its spelling unlisted", prefix: "x//y",
			stored: true, kept: true, deny: true,
			key: func(prefix, id string) string { return path.Join(prefix, "uploads", id, "files", "a.txt") },
			beside: func(prefix, id string) string {
				return path.Join(prefix, "uploads", id, manifest.ManifestFileNameGZ)
			}, refused: "x/y"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := writeSourceTree(t, files2052)
			id := fmt.Sprintf("20261209-%016x", time.Now().UnixNano())
			key := tc.key(tc.prefix, id)
			e.interruptedWithKeys(t, src, tc.prefix, id, map[string]string{
				"a.txt": key, "b.txt": manifest.UploadKey(tc.prefix, id, "files/b.txt")}, tc.stored)
			var beside string
			if tc.beside != nil {
				beside = tc.beside(tc.prefix, id)
				e.putKey(t, beside, "cargoship-test 2113: the manifest of an upload stored there")
			}
			require.NoError(t, os.Remove(filepath.Join(src, "a.txt")))
			if tc.deny {
				typed := manifest.UploadsPrefixes(tc.prefix)
				sweepEndpointDenying(t, "2026-01-01T00:00:00.000Z", func(r *http.Request) bool {
					q := r.URL.Query()
					listed := q.Get("prefix")
					return q.Has("list-type") && !q.Has("max-keys") && strings.HasSuffix(listed, "/"+id+"/manifest.") &&
						!strings.HasPrefix(listed, typed[0]) && !strings.HasPrefix(listed, typed[1])
				})
			}

			var out string
			var err error
			stderr := captureStderr(t, func() { out, err = runResumeCmd(t, id) })
			t.Log(stderr)
			if tc.deny {
				require.NoError(t, err, out)
				// #2381 review round 3: the spellings denied are said in one line.
				assert.Equal(t, 1, strings.Count(stderr, "⚠️  Could not check whether upload "+id+" is stored under "),
					"one line")
				assert.Contains(t, stderr, "s3://"+e.bucket+"/"+tc.refused+"/uploads/ or ")
				assert.Contains(t, stderr, ", other spellings of this prefix")
				assert.True(t, e.holds(t, beside), "%s stays", beside)
				assert.True(t, e.holds(t, key), "the resume keeps %s, in the root of an upload stored there", key)
				assert.Contains(t, stderr, "⚠️  Kept s3://"+e.bucket+"/"+key+", the stored copy of ")
				assert.Contains(t, stderr, ": an upload's manifest is stored in s3://"+e.bucket+"/"+
					path.Join(tc.refused, "uploads", id)+"/, the root it is in, so it may be that upload's.")
				return
			}
			if beside != "" {
				// #2381: beside is this upload ID's manifest, under the prefix
				// as path.Join cleans it, so the resume is refused before it
				// stores or deletes anything.
				require.Error(t, err, out)
				assert.Contains(t, err.Error(), "refusing to resume upload "+id+" under s3://"+e.bucket+"/"+tc.prefix+
					": it is complete under s3://"+e.bucket+"/"+tc.refused+", another spelling of this prefix")
				assert.True(t, e.holds(t, beside), "%s stays", beside)
				assert.True(t, e.holds(t, key), "%s stays", key)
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
