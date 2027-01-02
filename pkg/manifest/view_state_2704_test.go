package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// readBackView is view as a reader of its JSON gets it back, with what
// MarshalViewState encoded of it set on it. The JSON is the manifest
// cache's, ToCompactJSON, which records the format floor (#3166).
func readBackView(t *testing.T, view *Manifest) *Manifest {
	t.Helper()
	raw, err := view.ToCompactJSON()
	require.NoError(t, err)
	state, err := MarshalViewState(view)
	require.NoError(t, err)
	back, err := FromViewJSON(raw, state)
	require.NoError(t, err)
	return back
}

// TestViewState_AViewReadBackReadsItsKeysAsItDid pins #2704. A fleet
// writer's manifest cache saves the merged view of its dataset as JSON,
// which drops what the merge knew of each older version's entries: the
// prefix and bucket that version records (#2151). Read back, the view
// resolved such keys by the newest version's prefix, at objects never
// written. The writer took the file for lost and uploaded a full version.
// Read back with its state, each key resolves as in the view.
func TestViewState_AViewReadBackReadsItsKeysAsItDid(t *testing.T) {
	const v1 = "20261209-0000000000000001"
	for _, tc := range []struct {
		name  string
		chain []*Manifest
		read  string
		key   string // an older version's file key
		want  string // where the view reads it
	}{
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
// that its JSON doesn't keep is set again on the manifest read back (#2704).
func TestViewState_KeepsWhatTheViewKnows(t *testing.T) {
	view := &Manifest{Version: ManifestVersion, UploadID: "v3", Bucket: "b", Prefix: "p", SourcePath: "/src",
		Files: []FileEntry{{Path: "/src/a", S3Key: "q/uploads/v1/files/a"}, {Path: "/src/b", S3Key: "p/uploads/v3/files/b"},
			{Path: "/src/c", S3Key: "p/uploads/v2/files/c"}},
		Chunks: []ChunkEntry{{S3Key: "uploads/v3/shard-0/chunk-0.tar.zst"}, {S3Key: "q/uploads/v0/shard-0/chunk-1.tar.zst"}}}
	// #3168: the versions of its chain, which the prefix each entry is
	// recorded in is one of.
	view.chain = []viewVersion{{"v3", "p", "b"}, {"v2", "p", "b"}, {"v1", "q", "o"}, {"v0", "q", ""}}
	a, c := &view.Files[0], &view.Files[2]
	a.chainDepth, a.recordedIn = 2, entryPrefix{prefix: "q", bucket: "o", set: true}
	c.chainDepth = 1
	view.Chunks[1].recordedIn = entryPrefix{prefix: "q", set: true}

	back := readBackView(t, view)
	for i := range view.Files {
		w, g := &view.Files[i], &back.Files[i]
		assert.Equal(t, w.chainDepth, g.chainDepth, "file %d", i)
		assert.Equal(t, w.recordedIn, g.recordedIn, "file %d", i)
	}
	for i := range view.Chunks {
		assert.Equal(t, view.Chunks[i].recordedIn, back.Chunks[i].recordedIn, "chunk %d", i)
	}
	assert.Equal(t, view.chain, back.chain, "the versions of its chain")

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
		{"a file it doesn't hold", `{"version":3,"files":[{"index":2,"path":"/src/c","s3_key":"k/c","chain_depth":1}]}`},
		{"a negative index", `{"version":3,"files":[{"index":-1,"path":"/src/a","s3_key":"k/a","chain_depth":1}]}`},
		{"another path", `{"version":3,"files":[{"index":0,"path":"/src/b","s3_key":"k/a","chain_depth":1}]}`},
		{"another key", `{"version":3,"files":[{"index":0,"path":"/src/a","s3_key":"k/b","chain_depth":1}]}`},
		{"files out of order", `{"version":3,"files":[{"index":1,"path":"/src/b","s3_key":"k/b","chain_depth":1},` +
			`{"index":0,"path":"/src/a","s3_key":"k/a","chain_depth":1}]}`},
		{"a file twice", `{"version":3,"files":[{"index":0,"path":"/src/a","s3_key":"k/a","chain_depth":1},` +
			`{"index":0,"path":"/src/a","s3_key":"k/a","chain_depth":2}]}`},
		{"a negative depth", `{"version":3,"files":[{"index":0,"path":"/src/a","s3_key":"k/a","chain_depth":-1}]}`},
		{"a chunk it doesn't hold", `{"version":3,"chunks":[{"index":1,"s3_key":"c/1"}]}`},
		{"another chunk key", `{"version":3,"chunks":[{"index":0,"s3_key":"c/1"}]}`},
		// #3168: of the version before, which kept the keys of the forms
		// #3168 removed.
		{"the version before #3168's", `{"version":2,"files":[{"index":0,"path":"/src/a","s3_key":"k/a","chain_depth":1}]}`},
		{"a file recorded in a prefix no version of its chain records",
			`{"version":3,"files":[{"index":0,"path":"/src/a","s3_key":"k/a","recorded_in":{"prefix":"q","bucket":"o"}}]}`},
		{"a chunk recorded in a prefix no version of its chain records",
			`{"version":3,"chunks":[{"index":0,"s3_key":"c/0","recorded_in":{"prefix":"q","bucket":""}}],` +
				`"chain":[{"upload_id":"v3","prefix":"","bucket":""},{"upload_id":"v1","prefix":"q","bucket":"o"}]}`},
		{"a chain whose head isn't the manifest's", `{"version":3,"files":[{"index":0,"path":"/src/a","s3_key":"k/a",` +
			`"recorded_in":{"prefix":"q","bucket":"o"}}],"chain":[{"upload_id":"v1","prefix":"q","bucket":"o"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := m()
			require.Error(t, unmarshalViewState(got, []byte(tc.state)))
			assert.Equal(t, m(), got, "nothing is set")
		})
	}
	got := m()
	require.NoError(t, unmarshalViewState(got, nil))
	assert.Equal(t, m(), got, "no state sets nothing")
}
