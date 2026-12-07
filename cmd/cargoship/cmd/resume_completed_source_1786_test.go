package cmd

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestChangeSince pins the test #1786's review round 3 makes of a source a
// resume found an upload of completed: by size and modification time, as
// incremental planning and sync compare a file, a file new, changed or gone
// is a change, and a file the upload's exclude patterns keep out is none.
func TestChangeSince(t *testing.T) {
	stored := func(t *testing.T) (string, *manifest.Manifest) {
		t.Helper()
		src := t.TempDir()
		m := &manifest.Manifest{UploadID: "u-1786", SourcePath: src}
		for _, name := range []string{"a.txt", "b.txt"} {
			p := filepath.Join(src, name)
			require.NoError(t, os.WriteFile(p, []byte("cargoship-test 1786 "+name), 0o600))
			fi, err := os.Stat(p)
			require.NoError(t, err)
			m.Files = append(m.Files, manifest.FileEntry{Path: p, Size: fi.Size(), ModTime: fi.ModTime(),
				S3Key: "uploads/u-1786/files/" + name})
		}
		return src, m
	}
	for _, tc := range []struct {
		name      string
		edit      func(t *testing.T, src string)
		excludes  []string
		countGone bool
		want      sourceChange
	}{
		{"unchanged", func(*testing.T, string) {}, nil, true, sourceChange{}},
		{"a file new", func(t *testing.T, src string) {
			require.NoError(t, os.WriteFile(filepath.Join(src, "new-tonight.dat"), []byte("x"), 0o600))
		}, nil, true, sourceChange{added: 1}},
		{"a file touched", func(t *testing.T, src string) {
			require.NoError(t, os.Chtimes(filepath.Join(src, "a.txt"), time.Now(), time.Now().Add(-time.Hour)))
		}, nil, true, sourceChange{changed: 1}},
		{"a file rewritten", func(t *testing.T, src string) {
			require.NoError(t, os.WriteFile(filepath.Join(src, "b.txt"), []byte("cargoship-test 1786, longer"), 0o600))
		}, nil, true, sourceChange{changed: 1}},
		{"a file gone", func(t *testing.T, src string) {
			require.NoError(t, os.Remove(filepath.Join(src, "a.txt")))
		}, nil, true, sourceChange{gone: 1}},
		{"a file gone, from an incremental upload's chain", func(t *testing.T, src string) {
			require.NoError(t, os.Remove(filepath.Join(src, "a.txt")))
		}, nil, false, sourceChange{}},
		{"a file the upload excludes, new", func(t *testing.T, src string) {
			require.NoError(t, os.WriteFile(filepath.Join(src, "scratch.tmp"), []byte("x"), 0o600))
		}, []string{"*.tmp"}, true, sourceChange{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, m := stored(t)
			tc.edit(t, src)
			got, err := changeSince(m, src, tc.excludes, tc.countGone)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.want != sourceChange{}, got.any())
		})
	}

	t.Run("a source that can't be scanned", func(t *testing.T) {
		_, err := changeSince(&manifest.Manifest{UploadID: "u-1786"}, filepath.Join(t.TempDir(), "gone"), nil, true)
		assert.Error(t, err)
	})
	assert.Equal(t, "1 new, 2 changed and 3 gone", sourceChange{added: 1, changed: 2, gone: 3}.String())
}
