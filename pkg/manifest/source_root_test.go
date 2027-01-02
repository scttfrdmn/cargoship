package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// TestOutsideSourceRoot: the files a restore writes under their whole path
// because they aren't under the root the manifest records (#1713 review).
func TestOutsideSourceRoot(t *testing.T) {
	stored := func(paths ...string) []FileEntry {
		files := make([]FileEntry, len(paths))
		for i, p := range paths {
			files[i] = FileEntry{Path: p, S3Key: "k" + p, ObjectETag: "e", Mode: new(uint32(0o644))}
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
		// #1735 review: a root recorded relative or unclean, as `ghostship
		// run ./my-data` records it, holds the paths the scanner walked
		// under it.
		{"a relative root", &Manifest{SourcePath: "./src", Files: stored("src/a.txt", "src/sub/b.txt")},
			OutsideRoot{SourcePath: "./src"}},
		{"a relative source that is one file", &Manifest{SourcePath: "src", Files: stored("src")},
			OutsideRoot{SourcePath: "src"}},
		{"the working directory", &Manifest{SourcePath: ".", Files: stored("a.txt", "sub/b.txt", "./c.txt")},
			OutsideRoot{SourcePath: "."}},
		{"the working directory, and paths that leave it", &Manifest{SourcePath: ".",
			Files: stored("a.txt", "../b.txt", "..", "/etc/c")}, OutsideRoot{SourcePath: ".", Files: 3, First: ".."}},
		{"an unclean root", &Manifest{SourcePath: "/srv/./data", Files: stored("/srv/data/a.txt")},
			OutsideRoot{SourcePath: "/srv/./data"}},
		{"a path that leaves the root", &Manifest{SourcePath: "/srv/data", Files: stored("/srv/data/../other/a.txt")},
			OutsideRoot{SourcePath: "/srv/data", Files: 1, First: "/srv/data/../other/a.txt"}},
		{"an unclean Windows root", &Manifest{SourcePath: `C:\src\.\`, Files: stored(`C:\src\a.txt`)},
			OutsideRoot{SourcePath: `C:\src\.\`}},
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
// cross-version fixtures hold (v0.14.0 onward, chunked and direct) reaches
// restore's refusal of a file outside its root (#1713 review): each is
// refused at the format floor first (#3166), with the one message.
func TestOutsideSourceRoot_ReleasedFixtures(t *testing.T) {
	for path, data := range releasedManifests(t) {
		t.Run(path, func(t *testing.T) {
			m, err := FromJSONAuto(data)
			assert.Nil(t, m)
			requireFloorRefusal(t, err, floor.ManifestRefusal("manifest").Error())
		})
	}
}
