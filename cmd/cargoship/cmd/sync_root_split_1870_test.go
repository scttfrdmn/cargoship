package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestSplitByRoot pins how #1870's review round 2 splits a dataset by the
// source root it records: the files a scan of the root relates to are its
// own, which the deletion guard counts, and the stored files of other roots
// are named apart, once each.
func TestSplitByRoot(t *testing.T) {
	stored := func(p string) manifest.FileEntry { return manifest.FileEntry{Path: p, S3Key: "k/" + p} }
	for _, tc := range []struct {
		name       string
		root       string
		files      []manifest.FileEntry
		own, other []string
	}{
		{name: "one root", root: "/data/b", files: []manifest.FileEntry{stored("/data/b/x"), stored("/data/b/sub/y")},
			own: []string{"/data/b/x", "/data/b/sub/y"}},
		{name: "two roots", root: "/data/b",
			files: []manifest.FileEntry{stored("/data/b/x"), stored("/data/a/z"), stored("/data/a/w")},
			own:   []string{"/data/b/x"}, other: []string{"/data/a/w", "/data/a/z"}},
		{name: "a root that is a prefix of another's name isn't its root", root: "/data/b",
			files: []manifest.FileEntry{stored("/data/b/x"), stored("/data/bc/y")},
			own:   []string{"/data/b/x"}, other: []string{"/data/bc/y"}},
		{name: "a split file of another root is named once", root: "/data/b",
			files: []manifest.FileEntry{stored("/data/a/big"), stored("/data/a/big")},
			own:   []string{}, other: []string{"/data/a/big"}},
		{name: "a file of another root never stored isn't named", root: "/data/b",
			files: []manifest.FileEntry{stored("/data/b/x"), {Path: "/data/a/failed"}},
			own:   []string{"/data/b/x"}},
		{name: "a root recorded unclean holds the files under its cleaned form (#1782)", root: "./src",
			files: []manifest.FileEntry{stored("src/a.txt"), stored("other/b.txt")},
			own:   []string{"src/a.txt"}, other: []string{"other/b.txt"}},
		{name: "with no root recorded, every file is the root's", root: "",
			files: []manifest.FileEntry{stored("/data/b/x"), stored("/data/a/z")},
			own:   []string{"/data/b/x", "/data/a/z"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &manifest.Manifest{UploadID: "u1", SourcePath: tc.root, Files: tc.files}
			s := splitByRoot(m)
			own := make([]string, 0, len(s.own.Files))
			for _, f := range s.own.Files {
				own = append(own, f.Path)
			}
			assert.Equal(t, tc.own, own)
			assert.Equal(t, tc.other, s.other)
			assert.Equal(t, m.UploadID, s.own.UploadID)
			assert.Equal(t, m.SourcePath, s.own.SourcePath)
			assert.Len(t, m.Files, len(tc.files), "the dataset is left as it was")
		})
	}
}
