package pipeline

import (
	"context"
	"testing"
	"time"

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
}
