package manifest

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
)

// storedAt returns a stored entry for each path.
func storedAt(paths ...string) []FileEntry {
	files := make([]FileEntry, len(paths))
	for i, p := range paths {
		files[i] = FileEntry{Path: p, S3Key: "k" + p}
	}
	return files
}

// TestFilesOutsideRoot_WindowsRootsOnAnyOS (#1785): a root a Windows writer
// recorded relative ("data", `.\data`) or drive-relative ("C:foo") holds the
// `\`-separated paths it walked under it, on a reader of any OS. Only an
// absolute Windows root made `\` a separator, so on macOS and Linux each of
// its files counted as outside, and restore blamed a chain merged from
// different directories. A UNC root isn't the POSIX root it cleans to: a
// Unix `/srv/share` doesn't hold `\\srv\share`'s files, nor it the Unix one's.
// That holds for the slash form a Windows writer has recorded since v0.45.0
// (#1047), `//srv/share`, too (#1833 review).
func TestFilesOutsideRoot_WindowsRootsOnAnyOS(t *testing.T) {
	for _, c := range []struct {
		root  string
		files []string
		want  int
	}{
		{"data", []string{`data\x.txt`, `data\sub\y.txt`}, 0},
		{`.\data`, []string{`data\x.txt`}, 0},
		{`data\`, []string{`data\x.txt`}, 0},
		{`.`, []string{`x.txt`, `sub\y.txt`}, 0},
		{"C:foo", []string{`C:foo\x.txt`}, 0},
		{`C:foo\`, []string{`C:foo\x.txt`, `C:foo\sub\y.txt`}, 0},
		{`\\srv\share`, []string{`\\srv\share\x.txt`, `//srv/share/y.txt`}, 0},
		{`\\srv\share\`, []string{`\\srv\share\x.txt`}, 0},
		{"//srv/share", []string{"//srv/share/x.txt", `\\srv\share\y.txt`}, 0},
		{"/srv", []string{"///srv/x.txt"}, 0}, // three slashes aren't UNC

		{"data", []string{`other\x.txt`}, 1},
		{"data", []string{`data\..\other\x.txt`}, 1},
		{`.\data`, []string{`other\x.txt`}, 1},
		{`.`, []string{`..\x.txt`}, 1},
		{"C:foo", []string{`C:bar\x.txt`}, 1},
		{`\\srv\share`, []string{"/srv/share/x.txt"}, 1},
		{"/srv/share", []string{`\\srv\share\x.txt`}, 1},
		{"/", []string{`\\srv\share\x.txt`}, 1},
		{"//srv/share", []string{"/srv/share/x.txt"}, 1},
		{"/srv/share", []string{"//srv/share/x.txt"}, 1},
		{"/", []string{"//srv/share/x.txt"}, 1},

		{"data", []string{"data/x.txt"}, 0},
		{"data", []string{"other/x.txt"}, 1},
		{"/srv/share", []string{"/srv/share/x.txt"}, 0},
	} {
		got := FilesOutsideRoot(c.root, storedAt(c.files...))
		assert.Equal(t, c.want, got.Files, "root %q, files %q", c.root, c.files)
	}

	// A POSIX name may hold a `\`. Spelled with a "/" too, the path is a
	// POSIX one, so its `\` stays part of the name, except on a Windows
	// reader, where `\` is always a separator (filepath.ToSlash).
	if filepath.Separator == '/' {
		assert.Zero(t, FilesOutsideRoot("/srv", storedAt(`/srv/a\..\..\x`)).Files)
	}
}

// TestMixedSourceRoots_WindowsRootsOnAnyOS (#1785): spellings of one
// Windows root are one root on any OS, and a UNC root isn't a POSIX one. A
// UNC chain whose versions straddle v0.45.0 records `\\srv\share` and then
// `//srv/share` (#1047), one root (#1833 review).
func TestMixedSourceRoots_WindowsRootsOnAnyOS(t *testing.T) {
	chain := func(roots ...string) []*Manifest {
		var out []*Manifest
		for i, r := range roots {
			out = append(out, &Manifest{UploadID: string(rune('a' + i)), SourcePath: r})
		}
		return out
	}
	for _, roots := range [][]string{
		{"C:foo", `C:foo\`},
		{`C:foo/sub\`, "C:foo/sub"}, // a drive-relative root spelled with both separators (#1004)
		{"data", `.\data`, `data\`},
		{`\\srv\share`, `\\srv\share\`},
		{`\\srv\share\data`, "//srv/share/data"},
		{"//srv/share", "//srv/share/"},
		{"///srv/share", "/srv/share"},
	} {
		assert.Nil(t, MixedSourceRoots(chain(roots...)), "%q are one root", roots)
	}
	for _, roots := range [][]string{
		{`\\srv\share`, "/srv/share"},
		{"//srv/share", "/srv/share"},
		{"C:foo", "C:bar"},
		{"data", `other\data`},
	} {
		assert.Len(t, MixedSourceRoots(chain(roots...)), 2, "%q are two roots", roots)
	}
}
