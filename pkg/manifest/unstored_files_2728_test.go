package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestFromJSON_ChecksTheUnstoredFiles pins #2728's review round 8 nit.
// FromJSON counted a manifest's UnstoredFiles toward its limits but checked
// nothing of them, and the merge reads their paths for the rule for a rename
// only in case and for the root's reading. An entry that names a stored
// object, or whose path is no path a restore could place, is refused now,
// naming the field; and a view records none (MergeView), so one it writes is
// always read back.
func TestFromJSON_ChecksTheUnstoredFiles(t *testing.T) {
	read := func(t *testing.T, kept ...FileEntry) error {
		t.Helper()
		m := &Manifest{Version: ManifestVersion, UploadID: "u1", Files: []FileEntry{fileEntry("/src/a.txt", "uploads/u1/files/a.txt", 1)},
			UnstoredFiles: kept}
		data, err := m.ToJSON()
		require.NoError(t, err)
		_, err = FromJSON(data)
		return err
	}
	for _, tc := range []struct {
		name string
		f    FileEntry
		want string // the error's text, "" for none
	}{
		{name: "a POSIX path", f: FileEntry{Path: "/src/A.txt"}},
		{name: "a Windows path", f: FileEntry{Path: `C:\src\A.txt`}},
		{name: "a UNC path", f: FileEntry{Path: `\\srv\share\A.txt`}},
		{name: "a relative path", f: FileEntry{Path: "src/A.txt"}},
		{name: "one that names a stored object", f: FileEntry{Path: "/src/A.txt", S3Key: "uploads/u0/files/A.txt"},
			want: `manifest field unstored_files[1].s3_key: an entry kept with no stored copy names the object "uploads/u0/files/A.txt"`},
		{name: "an empty path", f: FileEntry{}, want: "manifest field unstored_files[1].path: empty"},
		{name: "a path with a NUL", f: FileEntry{Path: "/src/A\x00.txt"},
			want: `manifest field unstored_files[1].path: "/src/A\x00.txt" holds a NUL byte`},
		{name: "a path of only separators and dots", f: FileEntry{Path: `/../.\..`},
			want: `manifest field unstored_files[1].path: "/../.\\.." names no file, only separators, "." and ".."`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := read(t, FileEntry{Path: "/src/b.txt"}, tc.f)
			if tc.want == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Equal(t, tc.want, err.Error())
		})
	}

	t.Run("a view records none", func(t *testing.T) {
		v1 := recaseVersion(1, "", "/src", false, []FileEntry{fileEntry("/src/a.txt", "uploads/u1/files/d1a", 1), {Path: "/src/A.txt", Size: 1},
			{Size: 1}, {Path: "/src/\x00", Size: 1}, {Path: "/./..", Size: 1}})
		v2 := recaseVersion(2, "u1", "/src", true, []FileEntry{fileEntry("/src/b", "uploads/u2/files/d2b", 2)})
		view := MergeView([]*Manifest{v2, v1})
		assert.Equal(t, []string{"/src/A.txt"}, keptPaths2728(view.UnstoredFiles), "only the entry a reader takes back")
		data, err := view.ToJSON()
		require.NoError(t, err)
		_, err = FromJSON(data)
		assert.NoError(t, err, "the view is read back")
	})
}

// keptPaths2728 is the paths of files, in order.
func keptPaths2728(files []FileEntry) []string {
	out := []string{}
	for _, f := range files {
		out = append(out, f.Path)
	}
	return out
}
