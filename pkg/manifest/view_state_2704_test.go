package manifest

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// readBackView is view as a reader of its JSON gets it back, with what
// MarshalViewState encoded of it set on it.
func readBackView(t *testing.T, view *Manifest) *Manifest {
	t.Helper()
	raw, err := json.Marshal(view)
	require.NoError(t, err)
	state, err := MarshalViewState(view)
	require.NoError(t, err)
	back, err := FromJSON(raw)
	require.NoError(t, err)
	require.NoError(t, UnmarshalViewState(back, state))
	return back
}

// TestViewState_AViewReadBackReadsItsKeysAsItDid pins #2704. A fleet
// writer's manifest cache saves the merged view of its dataset as JSON,
// which drops what the merge knew of each older version's entries: the
// prefix and bucket that version records (#2151), whether its key is one a
// direct upload before #2052 stored under the prefix as path.Join cleaned
// it, and the format that wrote each chunk (#971). Read back, the view
// resolved such keys by the newest version's prefix and format, at objects
// never written: x//y/x/y/uploads/v1/files/a.txt for x/y/uploads/v1/files/a.txt.
// The writer took the file for lost and uploaded a full version. Read back
// with its state, each key resolves as in the view.
func TestViewState_AViewReadBackReadsItsKeysAsItDid(t *testing.T) {
	const v1 = "20261209-0000000000000001"
	cleaned := []*Manifest{
		{Version: "2.3", UploadID: "v2", DatasetID: "v1", VersionOrdinal: 2, PreviousManifestID: "v1", Bucket: "b",
			Prefix: "x//y", SourcePath: "/src", Files: []FileEntry{{Path: "/src/b.txt", S3Key: "x/y/uploads/v2/files/b.txt", Size: 1}}},
		{Version: "2.3", UploadID: "v1", DatasetID: "v1", VersionOrdinal: 1, Bucket: "b", Prefix: "x//y",
			SourcePath: "/src", Files: []FileEntry{{Path: "/src/a.txt", S3Key: "x/y/uploads/v1/files/a.txt", Size: 1}}},
	}
	for _, tc := range []struct {
		name  string
		chain []*Manifest
		read  string
		key   string // an older version's file key
		want  string // where the view reads it
	}{
		{name: "a direct file stored under the prefix cleaned (#2052)", chain: cleaned, read: "x//y",
			key: "x/y/uploads/v1/files/a.txt", want: "x/y/uploads/v1/files/a.txt"},
		{name: "a parent copied from another prefix (#2151)", read: "y",
			chain: chain2151("x", "y", false, FileEntry{Path: "/src/old.txt", S3Key: UploadKey("x", v1, "files/old.txt"), Size: 1}),
			key:   UploadKey("x", v1, "files/old.txt"), want: "y/uploads/" + v1 + "/files/old.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := MergeView(tc.chain)
			require.Equal(t, tc.want, NewObjectKeys(view, tc.read).Key(tc.key), "the view reads it where it is")
			back := readBackView(t, view)
			assert.Equal(t, tc.want, NewObjectKeys(back, tc.read).Key(tc.key), "read back, it reads it there too")

			// A fleet writer merges its next version over the view it read
			// back (cacheEffective), and saves that.
			next := &Manifest{Version: ManifestVersion, UploadID: "20261209-0000000000000009", Bucket: view.Bucket,
				Prefix: view.Prefix, SourcePath: "/src", PreviousManifestID: view.UploadID, DeletedPaths: []string{"/src/gone.txt"}}
			again := readBackView(t, MergeView([]*Manifest{next, back}))
			assert.Equal(t, tc.want, NewObjectKeys(again, tc.read).Key(tc.key), "and so does the view merged over it")
		})
	}
}

// TestViewState_KeepsWhatTheViewKnows pins that every field of the view
// that its JSON doesn't keep is set again on the manifest read back, and a
// chunk's writer's format with them (#2704).
func TestViewState_KeepsWhatTheViewKnows(t *testing.T) {
	view := &Manifest{Version: ManifestVersion, UploadID: "v3", Bucket: "b", Prefix: "/p", SourcePath: "/src",
		Files:  []FileEntry{{Path: "/src/a", S3Key: "k/a"}, {Path: "/src/b", S3Key: "k/b"}, {Path: "/src/c", S3Key: "k/c"}},
		Chunks: []ChunkEntry{{S3Key: "c/0"}, {S3Key: "c/1"}}}
	view.readUnrooted, view.merged, view.compacted = true, true, true
	a, c := &view.Files[0], &view.Files[2]
	a.chainDepth, a.fullKey, a.cleanedKey, a.recordedIn = 2, true, true, entryPrefix{prefix: "q", bucket: "o", set: true}
	c.chainDepth, c.ancestorKey, c.ancestorOf = 1, true, ancestorRoot{version: "v2", root: "v1"}
	view.Files[1].ancestorErr, view.Files[1].ancestorOf = errors.New("S3 denied the listing"), ancestorRoot{version: "v2", root: "v1"}
	view.Chunks[1].writerVersion, view.Chunks[1].recordedIn = "2.0", entryPrefix{prefix: "q", set: true}

	back := readBackView(t, view)
	assert.False(t, back.readUnrooted, "the #2704 review, round 2, 3: a listing's verdict, never kept")
	assert.True(t, back.merged)
	assert.True(t, back.compacted)
	for i := range view.Files {
		w, g := &view.Files[i], &back.Files[i]
		assert.Equal(t, w.chainDepth, g.chainDepth, "file %d", i)
		assert.Equal(t, w.fullKey, g.fullKey, "file %d", i)
		assert.Equal(t, w.cleanedKey, g.cleanedKey, "file %d", i)
		assert.Equal(t, w.recordedIn, g.recordedIn, "file %d", i)
		assert.Equal(t, w.ancestorOf, g.ancestorOf, "file %d", i)
		// The #2704 review, 1 and 2: never the listing's verdict, which
		// MarkCachedView judges again.
		assert.False(t, g.ancestorKey, "file %d", i)
		assert.NoError(t, g.ancestorErr, "file %d", i)
	}
	for i := range view.Chunks {
		assert.Equal(t, view.Chunks[i].writerVersion, back.Chunks[i].writerVersion, "chunk %d", i)
		assert.Equal(t, view.Chunks[i].recordedIn, back.Chunks[i].recordedIn, "chunk %d", i)
	}
	assert.Equal(t, "2.0", back.Chunks[1].WriterVersion(back.Version))

	own := &Manifest{Version: ManifestVersion, UploadID: "v1", Files: []FileEntry{{Path: "/src/a", S3Key: "k/a"}}}
	state, err := MarshalViewState(own)
	require.NoError(t, err)
	assert.Nil(t, state, "a version read on its own knows nothing more")
}

// TestViewState_RefusesAStateOfAnotherManifest pins that a state is set only
// on the manifest it was encoded with, and then whole or not at all (#2704).
// Each is of this build's version (viewStateVersion, the #2775 review, round
// 4), so it is refused for what it says.
func TestViewState_RefusesAStateOfAnotherManifest(t *testing.T) {
	m := func() *Manifest {
		return &Manifest{Version: ManifestVersion, UploadID: "v3", Files: []FileEntry{{Path: "/src/a", S3Key: "k/a"},
			{Path: "/src/b", S3Key: "k/b"}}, Chunks: []ChunkEntry{{S3Key: "c/0"}}}
	}
	for _, tc := range []struct{ name, state string }{
		{"not JSON", `{`},
		{"a file it doesn't hold", `{"version":3,"merged":true,"files":[{"index":2,"path":"/src/c","s3_key":"k/c","full_key":true}]}`},
		{"a negative index", `{"version":3,"files":[{"index":-1,"path":"/src/a","s3_key":"k/a","full_key":true}]}`},
		{"another path", `{"version":3,"files":[{"index":0,"path":"/src/b","s3_key":"k/a","full_key":true}]}`},
		{"another key", `{"version":3,"files":[{"index":0,"path":"/src/a","s3_key":"k/b","full_key":true}]}`},
		{"files out of order", `{"version":3,"files":[{"index":1,"path":"/src/b","s3_key":"k/b","full_key":true},` +
			`{"index":0,"path":"/src/a","s3_key":"k/a","full_key":true}]}`},
		{"a file twice", `{"version":3,"files":[{"index":0,"path":"/src/a","s3_key":"k/a","full_key":true},` +
			`{"index":0,"path":"/src/a","s3_key":"k/a","cleaned_key":true}]}`},
		{"a negative depth", `{"version":3,"files":[{"index":0,"path":"/src/a","s3_key":"k/a","chain_depth":-1}]}`},
		{"a merged file of no version", `{"version":3,"files":[{"index":0,"path":"/src/a","s3_key":"k/a","ancestor_of":{"version":"","root":"v1"}}]}`},
		{"a merged file of a root that isn't an upload ID", `{"version":3,"files":[{"index":0,"path":"/src/a","s3_key":"k/a",` +
			`"ancestor_of":{"version":"v2","root":"v/1"}}]}`},
		{"a chunk it doesn't hold", `{"version":3,"chunks":[{"index":1,"s3_key":"c/1","writer_version":"2.0"}]}`},
		{"another chunk key", `{"version":3,"chunks":[{"index":0,"s3_key":"c/1","writer_version":"2.0"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := m()
			require.Error(t, UnmarshalViewState(got, []byte(tc.state)))
			assert.Equal(t, m(), got, "nothing is set")
		})
	}
	got := m()
	require.NoError(t, UnmarshalViewState(got, nil))
	assert.Equal(t, m(), got, "no state sets nothing")
}

// viewOverCompacted2689 is the view of a version built on compacted2689, as
// read from x//y with lister: the compacted version's data.bin, a file of
// its root v1 under x/y, judged by that listing (markCompactedAncestors).
func viewOverCompacted2689(t *testing.T, lister *treeLister) *Manifest {
	t.Helper()
	compacted := compacted2689()
	markCompactedAncestors(context.Background(), lister, "b", "x//y", compacted)
	next := &Manifest{Version: "2.3", UploadID: "v3", DatasetID: "v1", Bucket: "b", Prefix: "x//y", SourcePath: "/src",
		PreviousManifestID: "v2", ChecksumAlgorithm: ChecksumAlgorithmSHA256,
		Files: []FileEntry{fileOf2689("/src/new.txt", "x//y/uploads/v3/files/new.txt")}}
	return MergeView([]*Manifest{next, compacted})
}

// TestViewState_AListingsVerdictIsJudgedAgainOnceReadBack pins the #2704
// review, findings 1 and 2. The view's state kept whether the listing of the
// cleaned prefix's uploads/ trees let a compacted version's file of its root
// be read where the root stored it (ancestorKey), or why it didn't
// (ancestorErr): one listing's verdict, frozen in the manifest cache. Read
// back on every cycle, a listing that failed once refused the file for good,
// a dataset stored at x/y since was never seen, and the reason came back as
// text, which errors.As no longer matched. The state keeps which files are
// such files, and the view read back is judged again by a listing now
// (MarkCachedView), as a read of the chain from S3 judges it.
func TestViewState_AListingsVerdictIsJudgedAgainOnceReadBack(t *testing.T) {
	const cleaned, typed = "x/y/uploads/v1/files/data.bin", "x//y/x/y/uploads/v1/files/data.bin"
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied"}
	held := []string{"x/y/uploads/v7/manifest.json.gz"}
	for _, tc := range []struct {
		name          string
		saved, now    *treeLister
		want          string // where data.bin is read
		refused, held bool   // the reason, and whether it names a dataset at x/y
	}{
		{name: "a listing that failed works now", saved: &treeLister{err: denied}, now: &treeLister{}, want: cleaned},
		{name: "a dataset stored at x/y since", saved: &treeLister{}, now: &treeLister{keys: held}, want: typed,
			refused: true, held: true},
		{name: "a listing that fails now", saved: &treeLister{}, now: &treeLister{err: denied}, want: typed, refused: true},
		{name: "a listing that failed fails again", saved: &treeLister{err: denied}, now: &treeLister{err: denied},
			want: typed, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			back := readBackView(t, viewOverCompacted2689(t, tc.saved))
			MarkCachedView(context.Background(), tc.now, "b", "x//y", back)
			k := NewObjectKeys(back, "x//y")
			assert.Equal(t, tc.want, k.Key(cleaned))
			err := k.CompactedRootErr(k.Key(cleaned))
			if !tc.refused {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			if tc.held {
				assert.True(t, errors.As(err, new(*compactedRootHeldError)), "the reason names the dataset: %v", err)
				return
			}
			assert.True(t, errors.As(err, new(*compactedRootError)), "the listing's reason: %v", err)
			assert.True(t, isAccessDenied(err), "S3's refusal, as a read from S3 gives it: %v", err)
		})
	}
}
