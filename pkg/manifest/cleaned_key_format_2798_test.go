package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestObjectKeys_AFilesCleanedKeyIsReadThereByItsFormatsLayoutAlone pins
// #2798. cleanedFileKey bound an entry's own path in its upload's root under
// the prefix as path.Join cleaned it whatever the manifest's format and
// whatever the key's name, so a version planted under x//y, at format 2.2 or
// 2.3, read x/y/uploads/u/manifest.json.gz, a chunk, or a control object as
// a file of a path it chose, and restore wrote those bytes there. It reads
// one there now only where a direct upload of a release that wrote its
// format stored a file, as a duplicate's is read (duplicateKeyOfFormat, the
// #2775 review, round 2): directly in the root at format 2.2 alone, in
// files/ at 2.2 or 2.3, and never directly in the root at a stored object's
// name. A name in files/ is the upload's own file's, a tree of the source
// shaped like an upload's root included (the #2106 review).
func TestObjectKeys_AFilesCleanedKeyIsReadThereByItsFormatsLayoutAlone(t *testing.T) {
	file := func(version, path, key string) *Manifest {
		return &Manifest{Version: version, UploadID: "u", DatasetID: "u", Prefix: "x//y", Bucket: "b", SourcePath: "/src",
			Files: []FileEntry{{Path: path, S3Key: key, Size: 4}}}
	}
	for name, tc := range map[string]struct {
		version, path, key string
		read               bool
	}{
		"format 2.3, the manifest at the cleaned prefix":        {"2.3", "/src/manifest.json.gz", "x/y/uploads/u/manifest.json.gz", false},
		"format 2.2, the manifest at the cleaned prefix":        {"2.2", "/src/manifest.json.gz", "x/y/uploads/u/manifest.json.gz", false},
		"format 2.2, a partial manifest at the cleaned prefix":  {"2.2", "/src/manifest.partial.json", "x/y/uploads/u/manifest.partial.json", false},
		"format 2.2, a chunk at the cleaned prefix":             {"2.2", "/src/shard-0/chunk-0.tar.zst", "x/y/uploads/u/shard-0/chunk-0.tar.zst", false},
		"format 2.3, a file in the root, not files/":            {"2.3", "/src/a.txt", "x/y/uploads/u/a.txt", false},
		"format 2.4, a file in files/":                          {"2.4", "/src/a.txt", "x/y/uploads/u/files/a.txt", false},
		"format 2.3, a manifest's name in a tree of the source": {"2.3", "/src/d/uploads/w/manifest.json.gz", "x/y/uploads/u/files/d/uploads/w/manifest.json.gz", true},
		"format 2.2, a chunk's name in a tree of the source":    {"2.2", "/src/d/uploads/w/shard-1/chunk-3.tar.zst", "x/y/uploads/u/files/d/uploads/w/shard-1/chunk-3.tar.zst", true},
		"format 2.2, a file in the root (v0.31.0 to v0.43.x)":   {"2.2", "/src/a.txt", "x/y/uploads/u/a.txt", true},
		"format 2.2, manifest.yaml in the root":                 {"2.2", "/src/manifest.yaml", "x/y/uploads/u/manifest.yaml", true},
		"format 2.2, a file in files/ (v0.44.0 to v0.50.x)":     {"2.2", "/src/a.txt", "x/y/uploads/u/files/a.txt", true},
		"format 2.3, a file in files/ (v0.51.0 and v0.51.1)":    {"2.3", "/src/a.txt", "x/y/uploads/u/files/a.txt", true},
		"format 2.3, a file in files/ named like a manifest":    {"2.3", "/src/manifest.json.gz", "x/y/uploads/u/files/manifest.json.gz", true},
	} {
		t.Run(name, func(t *testing.T) {
			m := file(tc.version, tc.path, tc.key)
			k := NewObjectKeys(m, "x//y")
			view := MergeChain([]*Manifest{m})
			if tc.read {
				assert.Equal(t, tc.key, k.Key(tc.key), "a file a release of its format stored there is read there")
				assert.Equal(t, tc.key, NewObjectKeys(view, "x//y").Key(tc.key), "in a chain's merged view too")
				return
			}
			assert.Equal(t, "x//y/"+tc.key, k.Key(tc.key), "it is read as typed, where nothing was stored")
			assert.False(t, k.InCleanedPrefix(tc.key))
			assert.Equal(t, "x//y/"+tc.key, NewObjectKeys(view, "x//y").Key(tc.key), "in a chain's merged view too")
		})
	}
}

// TestViewState_AStateSavedBeforeTheCleanedKeysGateIsntTrusted pins
// #2798's view state. A state keeps which entries a view reads by their own
// path in their upload's root under the prefix cleaned (cleaned_key), as
// MergeChain judged it, and the read back sets it as it is. One saved
// before cleanedFileKey held such a key to its format's layout and refused
// a stored object's name marks entries it refuses now, so it is at an
// earlier version (viewStateVersion), and is refused: the view is read from
// S3 again.
func TestViewState_AStateSavedBeforeTheCleanedKeysGateIsntTrusted(t *testing.T) {
	const key = "x/y/uploads/u/manifest.json.gz"
	m := &Manifest{Version: "2.3", UploadID: "u", DatasetID: "u", Prefix: "x//y", Bucket: "b", SourcePath: "/src",
		Files: []FileEntry{{Path: "/src/manifest.json.gz", S3Key: key, Size: 4}}}
	state := `{"version":2,"files":[{"index":0,"path":"/src/manifest.json.gz","s3_key":"` + key + `","cleaned_key":true}]}`
	err := UnmarshalViewState(m, []byte(state))
	assert.Error(t, err, "a state saved before #2798 was trusted")
	assert.Equal(t, "x//y/"+key, NewObjectKeys(m, "x//y").Key(key), "it is read as typed, where nothing was stored")
}
