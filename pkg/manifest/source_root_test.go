package manifest

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestOutsideSourceRoot: the files a restore writes under their whole path
// because they aren't under the root the manifest records (#1713 review).
func TestOutsideSourceRoot(t *testing.T) {
	stored := func(paths ...string) []FileEntry {
		files := make([]FileEntry, len(paths))
		for i, p := range paths {
			files[i] = FileEntry{Path: p, S3Key: "k" + p}
		}
		return files
	}
	tests := []struct {
		name string
		m    *Manifest
		want OutsideRoot
	}{
		{"every file under the root", &Manifest{SourcePath: "/data", Files: stored("/data/a.txt", "/data/sub/b.txt")},
			OutsideRoot{SourcePath: "/data"}},
		{"a root with a trailing slash", &Manifest{SourcePath: "/data/", Files: stored("/data/a.txt")},
			OutsideRoot{SourcePath: "/data/"}},
		{"a source that is one file", &Manifest{SourcePath: "/data/a.txt", Files: stored("/data/a.txt")},
			OutsideRoot{SourcePath: "/data/a.txt"}},
		{"the filesystem root", &Manifest{SourcePath: "/", Files: stored("/a.txt", "/etc/b")}, OutsideRoot{SourcePath: "/"}},
		{"a Windows source", &Manifest{SourcePath: `C:\src`, Files: stored("C:/src/a.txt", `C:\src\sub\b.txt`)},
			OutsideRoot{SourcePath: `C:\src`}},
		{"a sibling that shares the root's name as a prefix", &Manifest{SourcePath: "/data", Files: stored("/data/a", "/database/b")},
			OutsideRoot{SourcePath: "/data", Files: 1, First: "/database/b"}},
		{"a compacted chain of two roots", &Manifest{SourcePath: "/B", Files: stored("/B/y.txt", "/A/y.txt", "/A/x.txt")},
			OutsideRoot{SourcePath: "/B", Files: 2, First: "/A/x.txt"}},
		{"an entry never stored", &Manifest{SourcePath: "/B", Files: []FileEntry{{Path: "/A/x.txt"}}},
			OutsideRoot{SourcePath: "/B"}},
		{"no root recorded", &Manifest{Files: stored("/A/x.txt")}, OutsideRoot{}},
		{"no manifest", nil, OutsideRoot{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, OutsideSourceRoot(tt.m))
		})
	}
}

// TestOutsideSourceRoot_ReleasedFixtures: no released manifest the
// cross-version fixtures hold (v0.14.0 onward, chunked and direct) has a file
// outside its root, so restore's refusal can't fire on one (#1713 review).
func TestOutsideSourceRoot_ReleasedFixtures(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("..", "..", "tests", "e2e", "testdata", "archives", "*", "*", "objects",
		"archives", "uploads", "*", "manifest.json.gz"))
	require.NoError(t, err)
	require.NotEmpty(t, paths, "the fixtures are found")
	for _, p := range paths {
		data, err := os.ReadFile(p)
		require.NoError(t, err)
		m, err := FromJSONAuto(data)
		require.NoError(t, err, p)
		require.NotEmpty(t, m.SourcePath, p)
		require.NotEmpty(t, m.Files, p)
		assert.Zero(t, OutsideSourceRoot(m).Files, "%s (%s)", p, m.Version)
	}
}
