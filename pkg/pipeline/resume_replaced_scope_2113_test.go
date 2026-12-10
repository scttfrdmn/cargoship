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
		// inRoot is whether a kept object is in the upload's own root, root
		// (p/uploads/u/ when empty), though it isn't one of its chunks or
		// files: its manifest, or a file of a release before v0.44.0.
		inRoot bool
		root   string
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
		{name: "the upload's own final manifest", key: "p/uploads/u/" + manifest.ManifestFileNameGZ, kept: true, inRoot: true},
		{name: "the upload's own partial manifest", key: "p/uploads/u/" + manifest.PartialManifestFileNameGZ, kept: true,
			inRoot: true},
		{name: "a file a direct upload from v0.31.0 to v0.43.x stored", key: "p/uploads/u/a.txt", kept: true, inRoot: true},
		{name: "the upload's own chunk, named by a file entry", key: "p/" + replacedChunk3, kept: true, inRoot: true},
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
			at: "p/uploads/u/" + manifest.ManifestFileNameGZ, kept: true, inRoot: true},
		{name: "a chunk key naming one of the upload's files", chunk: true, key: "uploads/u/files/a.txt",
			at: "p/uploads/u/files/a.txt", kept: true, inRoot: true},
		{name: "a chunk key naming the final manifest under a pre-#1012 state's root", prefix: "p/", chunk: true,
			key: "uploads/u/" + manifest.ManifestFileNameGZ, at: "p//uploads/u/" + manifest.ManifestFileNameGZ, kept: true,
			inRoot: true, root: "p//uploads/u/"},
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
				// Booked at what S3 stores of it (#2110 item 3): a file's size; a
				// chunk's files' bytes, an estimate, since its entry proves no
				// size and the store's HEAD answers none (#2115 review).
				want := ClassTotal{Objects: 1, Bytes: 10, Stored: 10, Estimated: tc.chunk}
				assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandard: want},
					p.replacedDeleted, "and booked deleted")
				assert.NotContains(t, stderr, "Kept")
				assert.Contains(t, stdout, "🧹 Deleted 1 stored object this resume left out of the manifest")
				return
			}
			assert.True(t, held, "an object that isn't the upload's own is kept")
			assert.Zero(t, store.deletes, "no delete is sent")
			assert.Empty(t, p.replacedDeleted, "nothing is booked deleted")
			assert.Empty(t, p.undeleted, "nor left: it isn't a chunk or file the upload stored")
			if tc.inRoot {
				root := tc.root
				if root == "" {
					root = "p/uploads/u/"
				}
				assert.Contains(t, stderr, keptLine(at, what)+"it is in upload u's root, s3://b/"+root+
					", but isn't one of its chunks or files there. The resume doesn't delete it, and the budget doesn't count it\n")
				assert.NotContains(t, stderr, "another upload's", "#2114 review: it is in the upload's own root")
			} else {
				assert.Contains(t, stderr, keptLine(at, what)+"it isn't a chunk or file in upload u's own root, s3://b/")
				assert.Contains(t, stderr, "so it may be another upload's object. The resume doesn't delete it, and the "+
					"budget doesn't count it\n")
			}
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
				assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandard: {Objects: 1, Bytes: 10, Stored: 10}},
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

// TestCleanedFilesRoot pins where a resume looks for the files a direct
// upload before #2052 stored under its prefix as path.Join cleaned it: the
// cleaned prefix's uploads/<id>/files/, the bucket root's for a prefix that
// cleans to it, and none for a prefix path.Join keeps, or an upload ID that
// isn't one key segment.
func TestCleanedFilesRoot(t *testing.T) {
	for _, tc := range []struct{ prefix, id, want string }{
		{prefix: "x//y", id: "u", want: "x/y/uploads/u/files/"},
		{prefix: "x/../y", id: "u", want: "y/uploads/u/files/"},
		{prefix: "x/..", id: "u", want: "uploads/u/files/"},
		{prefix: ".", id: "u", want: "uploads/u/files/"},
		{prefix: "/x/../", id: "u", want: "uploads/u/files/"},
		{prefix: "p", id: "u"},
		{prefix: "", id: "u"},
		{prefix: "x/..", id: ""},
		{prefix: "x/..", id: "."},
		{prefix: "x/..", id: ".."},
		{prefix: "x/..", id: "u/v"},
		{prefix: "x//y", id: "u/v"},
	} {
		p := &Pipeline{config: &PipelineConfig{S3Prefix: tc.prefix, UploadID: tc.id}}
		assert.Equal(t, tc.want, p.cleanedFilesRoot(), "prefix %q, upload %q", tc.prefix, tc.id)
	}
}

// TestDeleteReplaced_AFileAtTheBucketRootUnderARootDetour pins #2113 for a
// direct upload stored before #2052 under a prefix that cleans to the bucket
// root, x/.. or ".", which `cargoship resume` still finishes (#2107). That
// run path.Join-ed the prefix, so it stored each file at the bucket root's
// uploads/<id>/files/, for which manifest.CleanedFilesRoot names no root: a
// bucket-root upload's own files are there, and nothing tells the two apart.
// The resume sends again each such file the source still has, to its key
// under the prefix as typed, and deletes the copy of one the source no longer
// has, as #2107's TestResume_ADirectUploadAtARootDetourDropsAFileTheSourceNoLongerHas
// pins. That root is the bucket-root dataset's, so it is deleted only when no
// upload's manifest is stored in it, as under any other prefix cleaned.
func TestDeleteReplaced_AFileAtTheBucketRootUnderARootDetour(t *testing.T) {
	const key = "uploads/u/files/a.txt"
	for _, tc := range []struct {
		name, prefix string
		key          string // key when empty
		others       []string
		kept         bool
	}{
		{name: "x/.., no manifest in its root", prefix: "x/.."},
		{name: ".", prefix: "."},
		{name: "x/y/../..", prefix: "x/y/../.."},
		{name: "a manifest under the prefix as typed", prefix: "x/..",
			others: []string{"x/../uploads/u/" + manifest.PartialManifestFileNameGZ}},

		{name: "a bucket-root upload's manifest in its root", prefix: "x/..",
			others: []string{"uploads/u/" + manifest.ManifestFileNameGZ}, kept: true},
		{name: "a bucket-root upload's partial manifest in its root", prefix: "x/..",
			others: []string{"uploads/u/" + manifest.PartialManifestFileNameGZ}, kept: true},
		{name: "a manifest in its root's pre-#1012 form", prefix: "x/..",
			others: []string{"/uploads/u/" + manifest.ManifestFileNameGZ}, kept: true},
		{name: "another upload's file at the root", prefix: "x/..", key: "uploads/v/files/a.txt", kept: true},
		{name: "a key at the root that climbs out of it", prefix: "x/..", key: "uploads/u/files/../../v/files/a.txt",
			kept: true},
		{name: "a key at the root that isn't a file's", prefix: "x/..", key: "uploads/u/a.txt", kept: true},
		{name: "a prefix that doesn't clean to the root", prefix: "x/../y", kept: true},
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
			p := replacedPipeline(t, store, tc.prefix, "STANDARD", nil)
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
				assert.False(t, stays, "the copy is deleted where the run before #2052 stored it")
				assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandard: {Objects: 1, Bytes: 10, Stored: 10}},
					p.replacedDeleted)
				assert.NotContains(t, stderr, "Kept")
				return
			}
			assert.True(t, stays, "kept: it may be the bucket-root upload's")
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
// object the resume couldn't delete, erring high (#1959). So is one at the
// bucket root, under a prefix that cleans to it.
func TestDeleteReplaced_AFileUnderThePrefixCleanedWhoseRootCantBeListed(t *testing.T) {
	for _, tc := range []struct{ prefix, key, root string }{
		{prefix: "x//y", key: "x/y/uploads/u/files/a.txt", root: "x/y/uploads/u/"},
		{prefix: "x/..", key: "uploads/u/files/a.txt", root: "uploads/u/"},
	} {
		t.Run(tc.prefix, func(t *testing.T) {
			store := &listDeniedStore{held: map[string]bool{tc.key: true}}
			p := sweepPipeline(time.Now())
			p.config.S3Client, p.config.S3Prefix, p.config.S3StorageClass, p.config.Quiet = store.client(t), tc.prefix,
				"STANDARD", false
			p.replacedFiles = []manifest.FileEntry{droppedFile(tc.key)}
			stderr := captureStderr(t, func() { p.deleteReplaced(context.Background()) })
			t.Log(stderr)
			assert.Empty(t, store.deleted, "no delete is sent")
			assert.True(t, store.held[tc.key])
			assert.Empty(t, p.replacedDeleted)
			assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandard: {Objects: 1, Bytes: 10, Stored: 10}},
				p.undeleted, "the budget counts it, as one the resume couldn't delete")
			assert.Contains(t, stderr, keptLine(tc.key, droppedFileWhat)+"the resume couldn't check whether an upload's "+
				"manifest is stored in s3://b/"+tc.root+", the root it is in (")
			assert.Contains(t, stderr, "cargoship-test 2113")
			assert.Contains(t, stderr, "The resume doesn't delete it; the budget counts it")
		})
	}
}

// TestDeleteReplaced_AnUncheckedFileS3DoesntHold pins #2114 review M11: a
// file under the prefix cleaned whose root can't be listed, and that a HEAD
// finds S3 doesn't hold, is neither counted nor said, as deleteReplaced books
// nothing for any object S3 doesn't hold (#2056 review round 2, N1).
func TestDeleteReplaced_AnUncheckedFileS3DoesntHold(t *testing.T) {
	const key = "x/y/uploads/u/files/a.txt"
	store := &listDeniedStore{held: map[string]bool{}}
	p := sweepPipeline(time.Now())
	p.config.S3Client, p.config.S3Prefix, p.config.S3StorageClass, p.config.Quiet = store.client(t), "x//y", "STANDARD", false
	p.replacedFiles = []manifest.FileEntry{droppedFile(key)}
	stderr := captureStderr(t, func() { p.deleteReplaced(context.Background()) })
	t.Log(stderr)
	assert.Empty(t, store.deleted, "no delete is sent")
	assert.Empty(t, p.replacedDeleted)
	assert.Empty(t, p.undeleted, "S3 doesn't hold it, so the budget doesn't count it")
	assert.NotContains(t, stderr, "Kept")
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
