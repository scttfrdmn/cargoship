package pipeline

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// droppedFile is the entry of a.txt, a file the source no longer has, that a
// resume left out of its manifest, as its partial manifest recorded it: at
// key, of 10 bytes.
func droppedFile(key string) manifest.FileEntry {
	return manifest.FileEntry{Path: "/src/a.txt", S3Key: key, Size: 10}
}

// droppedFileWhat is how deleteReplaced names droppedFile's object.
const droppedFileWhat = "the stored copy of /src/a.txt, a file the source no longer has"

// keptLine is the start of the warning deleteReplaced gives for the object
// at key, which it keeps because it isn't the upload's own (#2113).
func keptLine(key, what string) string {
	return "⚠️  Kept s3://b/" + key + ", " + what + ": "
}

// TestDeleteReplaced_DeletesOnlyTheUploadsOwnObjects pins #2113. Once its
// final manifest is stored, a resume deletes the objects it left out of it
// (#1440, #1959): a chunk at the key objectKeyFor resolves the entry's
// relative key to, a direct file at the key its entry records, as written.
// Both keys come from the partial manifest, and nothing checked that they
// are the upload's: an entry naming another upload's file, its chunk, or
// the upload's own manifest, just stored, had that object deleted, booked
// as this resume's deletion. Only a chunk under the upload's own
// uploads/<id>/shard-<n>/, and a file under its files/, with no ".", ".." or
// empty segment there, is deleted now, as the sweep deletes only those
// (#2043). Any other is kept, named on stderr, and not booked.
func TestDeleteReplaced_DeletesOnlyTheUploadsOwnObjects(t *testing.T) {
	const chunkWhat = "a stored chunk this resume left out of the manifest"
	for _, tc := range []struct {
		name   string
		prefix string // the upload's; "p" when empty
		chunk  bool   // key is a chunk entry's, relative to the prefix; else a direct file entry's
		key    string // as the entry records it
		at     string // the object it names; key when empty
		kept   bool
	}{
		{name: "the upload's own file", key: "p/uploads/u/files/a.txt"},
		{name: "the upload's own file in a subdirectory", key: "p/uploads/u/files/d/e/a.txt"},
		{name: "the upload's own file named with dots", key: "p/uploads/u/files/.../..a"},
		{name: "the upload's own chunk", chunk: true, key: replacedChunk3, at: "p/" + replacedChunk3},
		{name: "the upload's own chunk under a pre-#1012 state's root", prefix: "p/", chunk: true, key: replacedChunk3,
			at: "p//" + replacedChunk3},
		{name: "the upload's own file at the bucket root", prefix: "-", key: "uploads/u/files/a.txt"},

		{name: "another upload's file", key: "p/uploads/v/files/a.txt", kept: true},
		{name: "a file of the upload's ID under another prefix", key: "q/uploads/u/files/a.txt", kept: true},
		{name: "an object at the bucket root", key: "a.txt", kept: true},
		{name: "an object under the prefix outside any upload", key: "p/a.txt", kept: true},
		{name: "the upload's own final manifest", key: "p/uploads/u/" + manifest.ManifestFileNameGZ, kept: true},
		{name: "the upload's own partial manifest", key: "p/uploads/u/" + manifest.PartialManifestFileNameGZ, kept: true},
		{name: "the upload's own chunk, named by a file entry", key: "p/" + replacedChunk3, kept: true},
		{name: "a file key that climbs out of the upload", key: "p/uploads/u/files/../../v/files/a.txt", kept: true},
		{name: "a file key with a dot segment", key: "p/uploads/u/files/./a.txt", kept: true},
		{name: "a file key with an empty segment", key: "p/uploads/u/files//a.txt", kept: true},
		{name: "a file key ending in a slash", key: "p/uploads/u/files/d/", kept: true},
		{name: "the upload's files/ itself", key: "p/uploads/u/files/", kept: true},
		{name: "a file of the bucket root's upload, from an upload under a prefix", key: "uploads/u/files/a.txt", kept: true},

		{name: "another upload's chunk", chunk: true, key: "uploads/v/shard-1/chunk-3.tar.zst",
			at: "p/uploads/v/shard-1/chunk-3.tar.zst", kept: true},
		{name: "a chunk key that climbs out of the upload", chunk: true,
			key: "uploads/u/shard-1/../../v/shard-1/chunk-3.tar.zst", at: "p/uploads/u/shard-1/../../v/shard-1/chunk-3.tar.zst",
			kept: true},
		{name: "a chunk key that climbs out of the prefix", chunk: true, key: "../q/" + replacedChunk3,
			at: "p/../q/" + replacedChunk3, kept: true},
		{name: "a chunk key naming the upload's final manifest", chunk: true, key: "uploads/u/" + manifest.ManifestFileNameGZ,
			at: "p/uploads/u/" + manifest.ManifestFileNameGZ, kept: true},
		{name: "a chunk key naming one of the upload's files", chunk: true, key: "uploads/u/files/a.txt",
			at: "p/uploads/u/files/a.txt", kept: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix, at := tc.prefix, tc.at
			switch prefix {
			case "":
				prefix = "p"
			case "-":
				prefix = ""
			}
			if at == "" {
				at = tc.key
			}
			store := &replacedStore{held: map[string]types.ObjectStorageClass{at: types.ObjectStorageClassStandard}}
			p := replacedPipeline(t, store, prefix, "STANDARD", nil)
			p.config.Quiet = false
			what := droppedFileWhat
			if tc.chunk {
				p.resumeIdx = &resumeIndex{perChunkBytes: map[string]int64{tc.key: 10}}
				p.replacedChunks = []manifest.ChunkEntry{{S3Key: tc.key}}
				what = chunkWhat
			} else {
				p.replacedFiles = []manifest.FileEntry{droppedFile(tc.key)}
			}
			var stdout string
			stderr := captureStderr(t, func() { stdout = captureStdout2004(t, func() { p.deleteReplaced(context.Background()) }) })
			t.Log(stderr)
			_, held := store.class(at)
			if !tc.kept {
				assert.False(t, held, "the upload's own object is deleted")
				assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandard: {Objects: 1, Bytes: 10}},
					p.replacedDeleted, "and booked deleted")
				assert.NotContains(t, stderr, "Kept")
				assert.Contains(t, stdout, "🧹 Deleted 1 stored object this resume left out of the manifest")
				return
			}
			assert.True(t, held, "an object that isn't the upload's own is kept")
			assert.Zero(t, store.deletes, "no delete is sent")
			assert.Empty(t, p.replacedDeleted, "nothing is booked deleted")
			assert.Empty(t, p.undeleted, "nor left: it may be another upload's")
			assert.Contains(t, stderr, keptLine(at, what))
			assert.Contains(t, stderr, "The resume doesn't delete it, and the budget doesn't count it")
			assert.NotContains(t, stdout, "🧹")
		})
	}
}

// TestDeleteReplaced_AFileUnderThePrefixCleaned pins #2113 for a direct
// upload stored before #2052 under a prefix path.Join cleans, x//y. Its files
// are under x/y/uploads/<id>/files/, which a resume reads (#2095,
// manifest.CleanedFilesRoot), and one the source no longer has is deleted
// there. That root is in the uploads/ tree of the dataset at x/y, though, and
// a manifest under x//y can claim the ID of an upload stored there (#2088
// review, H1): delete, prune and lifecycle act on such a key only when no
// manifest is stored in its root, and so does the resume now. Another
// upload's key there, or one that climbs out of the root, is kept, as one
// under the prefix as typed is.
func TestDeleteReplaced_AFileUnderThePrefixCleaned(t *testing.T) {
	const key = "x/y/uploads/u/files/a.txt"
	for _, tc := range []struct {
		name   string
		key    string // key when empty
		others []string
		kept   bool
	}{
		{name: "no manifest in its root"},
		{name: "another file in its root", others: []string{"x/y/uploads/u/files/b.txt"}},
		{name: "a manifest of another upload's ID beside its root", others: []string{"x/y/uploads/v/" + manifest.ManifestFileNameGZ}},
		{name: "a manifest under the prefix as typed", others: []string{"x//y/uploads/u/" + manifest.PartialManifestFileNameGZ}},

		{name: "a manifest in its root", others: []string{"x/y/uploads/u/" + manifest.ManifestFileNameGZ}, kept: true},
		{name: "a partial manifest in its root", others: []string{"x/y/uploads/u/" + manifest.PartialManifestFileNameGZ},
			kept: true},
		{name: "an encrypted manifest in its root", others: []string{"x/y/uploads/u/" + manifest.EncryptedManifestFileNameGZ},
			kept: true},
		{name: "a manifest in its root's pre-#1012 form", others: []string{"x/y//uploads/u/" + manifest.ManifestFileNameGZ},
			kept: true},
		{name: "another upload's file there", key: "x/y/uploads/v/files/a.txt", kept: true},
		{name: "a key there that climbs out of the root", key: "x/y/uploads/u/files/../../v/files/a.txt", kept: true},
		{name: "a key there that isn't a file's", key: "x/y/uploads/u/a.txt", kept: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := tc.key
			if k == "" {
				k = key
			}
			held := map[string]types.ObjectStorageClass{k: types.ObjectStorageClassStandard}
			for _, o := range tc.others {
				held[o] = types.ObjectStorageClassStandard
			}
			store := &replacedStore{held: held}
			p := replacedPipeline(t, store, "x//y", "STANDARD", nil)
			p.config.Quiet = false
			p.replacedFiles = []manifest.FileEntry{droppedFile(k)}
			stderr := captureStderr(t, func() { p.deleteReplaced(context.Background()) })
			t.Log(stderr)
			_, stays := store.class(k)
			for _, o := range tc.others {
				_, ok := store.class(o)
				assert.True(t, ok, "%s stays", o)
			}
			if !tc.kept {
				assert.False(t, stays, "the file is deleted where the run before #2052 stored it")
				assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandard: {Objects: 1, Bytes: 10}},
					p.replacedDeleted)
				assert.NotContains(t, stderr, "Kept")
				return
			}
			assert.True(t, stays, "kept: it may be another upload's")
			assert.Zero(t, store.deletes, "no delete is sent")
			assert.Empty(t, p.replacedDeleted)
			assert.Empty(t, p.undeleted)
			assert.Contains(t, stderr, keptLine(k, droppedFileWhat))
		})
	}
}

// listDeniedStore is an S3 endpoint that holds held: a HEAD of a key it
// holds answers 200, every listing is denied, and a DeleteObjects deletes
// the keys it names and lists each, keeping them in deleted.
type listDeniedStore struct {
	mu      sync.Mutex
	held    map[string]bool
	deleted []string
}

func (s *listDeniedStore) client(t *testing.T) *s3.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		switch r.Method {
		case http.MethodHead:
			if !s.held[strings.TrimPrefix(r.URL.Path, "/b/")] {
				w.WriteHeader(http.StatusNotFound)
			}
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `<Error><Code>AccessDenied</Code><Message>listing denied (cargoship-test 2113)</Message></Error>`)
		default:
			var req struct {
				Objects []struct {
					Key string `xml:"Key"`
				} `xml:"Object"`
			}
			_ = xml.NewDecoder(r.Body).Decode(&req)
			var b strings.Builder
			b.WriteString(`<DeleteResult>`)
			for _, o := range req.Objects {
				delete(s.held, o.Key)
				s.deleted = append(s.deleted, o.Key)
				fmt.Fprintf(&b, `<Deleted><Key>%s</Key></Deleted>`, o.Key)
			}
			b.WriteString(`</DeleteResult>`)
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, b.String())
		}
	}))
	t.Cleanup(srv.Close)
	return s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")})
}

// TestDeleteReplaced_AFileUnderThePrefixCleanedWhoseRootCantBeListed pins
// #2113 when the resume can't tell whether a manifest is stored in the root
// of a file under the prefix cleaned: the listing is denied. It keeps the
// file, as `cargoship delete` deletes nothing then, and says why. The file
// is most likely the upload's, so the budget counts it, as it counts an
// object the resume couldn't delete, erring high (#1959).
func TestDeleteReplaced_AFileUnderThePrefixCleanedWhoseRootCantBeListed(t *testing.T) {
	const key = "x/y/uploads/u/files/a.txt"
	store := &listDeniedStore{held: map[string]bool{key: true}}
	p := sweepPipeline(time.Now())
	p.config.S3Client, p.config.S3Prefix, p.config.S3StorageClass, p.config.Quiet = store.client(t), "x//y", "STANDARD", false
	p.replacedFiles = []manifest.FileEntry{droppedFile(key)}
	stderr := captureStderr(t, func() { p.deleteReplaced(context.Background()) })
	t.Log(stderr)
	assert.Empty(t, store.deleted, "no delete is sent")
	assert.True(t, store.held[key])
	assert.Empty(t, p.replacedDeleted)
	assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandard: {Objects: 1, Bytes: 10, Stored: 10}},
		p.undeleted, "the budget counts it, as one the resume couldn't delete")
	assert.Contains(t, stderr, keptLine(key, droppedFileWhat)+"the resume couldn't check whether an upload's manifest "+
		"is stored in s3://b/x/y/uploads/u/, the root it is in (")
	assert.Contains(t, stderr, "cargoship-test 2113")
	assert.Contains(t, stderr, "The resume doesn't delete it; the budget counts it")
}

// TestReportUnnamed_NamesOnlyTheUploadsOwnReplacedObjects pins #2113 for a
// ghostship cycle's resume, which deletes nothing: it names what it leaves
// under the upload, says a role with s3:DeleteObject can delete it, and
// counts it in the budget. It named and counted an object the partial
// manifest recorded at another upload's key too, so an operator who followed
// the line deleted that upload's data. Such an object is kept out of the
// line and the count, and named as kept.
func TestReportUnnamed_NamesOnlyTheUploadsOwnReplacedObjects(t *testing.T) {
	started := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	const own, other = "p/uploads/u/files/a.txt", "p/uploads/v/files/b.txt"
	p := sweepPipeline(started)
	p.config.SyncCycle, p.config.Quiet = resume.CycleGhostship, false
	p.directUploader = &DirectUploaderStage{}
	p.replacedFiles = []manifest.FileEntry{droppedFile(own), {Path: "/src/b.txt", S3Key: other, Size: 20}}
	f := &fakeSweep{objects: []types.Object{object(own, 10, started.Add(-time.Hour)), object(other, 20, started.Add(-time.Hour))}}
	stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, &manifest.Manifest{}) })
	t.Log(stderr)
	require.Empty(t, f.deleted)
	assert.Contains(t, stderr, "⚠️  This writer's role can't delete, by design, what upload u leaves under s3://b/p/uploads/u/: "+
		"1 stored object (10 B) this resume left out of its manifest, which the budget counts. It stays billed; a role "+
		"with s3:DeleteObject can delete it: s3://b/"+own+"\n")
	assert.Contains(t, stderr, keptLine(other, "the stored copy of /src/b.txt, a file the source no longer has"))
	assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandard: {Objects: 1, Bytes: 10, Stored: 10}},
		p.undeleted, "the budget counts the upload's own object only")

	// A file under the prefix cleaned whose root can't be listed isn't named
	// for deletion either, but is counted, as most likely the upload's.
	const cleaned = "x/y/uploads/u/files/a.txt"
	p = sweepPipeline(started)
	p.config.S3Prefix, p.config.SyncCycle, p.config.Quiet = "x//y", resume.CycleGhostship, false
	p.directUploader = &DirectUploaderStage{}
	p.replacedFiles = []manifest.FileEntry{droppedFile(cleaned)}
	f = &fakeSweep{listErr: errors.New("listing denied (cargoship-test 2113)")}
	stderr = captureStderr(t, func() { p.sweepWith(context.Background(), f, &manifest.Manifest{}) })
	t.Log(stderr)
	assert.Contains(t, stderr, keptLine(cleaned, droppedFileWhat)+"the resume couldn't check whether an upload's manifest "+
		"is stored in s3://b/x/y/uploads/u/, the root it is in (")
	assert.NotContains(t, stderr, "can delete it: s3://b/"+cleaned)
	assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandard: {Objects: 1, Bytes: 10, Stored: 10}},
		p.undeleted, "the budget counts it")
}
