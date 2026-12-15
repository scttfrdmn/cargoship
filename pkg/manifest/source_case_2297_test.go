package manifest

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// foldsCaseOn reports whether dir's filesystem opens a name under another
// case as the same file, by writing one and looking it up so.
func foldsCaseOn(t *testing.T, dir string) bool {
	t.Helper()
	p := filepath.Join(dir, ".case-oracle-Aa")
	require.NoError(t, os.WriteFile(p, nil, 0o600))
	defer func() { require.NoError(t, os.Remove(p)) }()
	_, err := os.Lstat(filepath.Join(dir, ".case-oracle-aA"))
	return err == nil
}

// TestProbeSourceFoldsCase: the probe answers as the filesystem does, by
// a name the source holds, and nil when no name tells (#2297).
func TestProbeSourceFoldsCase(t *testing.T) {
	want := foldsCaseOn(t, t.TempDir())

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "123"), nil, 0o600))
	assert.Nil(t, ProbeSourceFoldsCase(dir), "a name with no ASCII letter tells nothing")
	require.NoError(t, os.Mkdir(filepath.Join(dir, "Data"), 0o750))
	if got := ProbeSourceFoldsCase(dir); assert.NotNil(t, got) {
		assert.Equal(t, want, *got, "a directory's name tells")
	}

	file := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(file, "x.dat"), nil, 0o600))
	if got := ProbeSourceFoldsCase(file); assert.NotNil(t, got) {
		assert.Equal(t, want, *got, "a file's name tells")
	}

	if !want {
		// Two files whose names differ only in case: the other one isn't
		// the one looked up.
		two := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(two, "a"), nil, 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(two, "A"), nil, 0o600))
		if got := ProbeSourceFoldsCase(two); assert.NotNil(t, got) {
			assert.False(t, *got)
		}
	}

	assert.Nil(t, ProbeSourceFoldsCase(t.TempDir()), "an empty directory")
	assert.Nil(t, ProbeSourceFoldsCase(filepath.Join(t.TempDir(), "missing")))
	assert.Nil(t, ProbeSourceFoldsCase(filepath.Join(file, "x.dat")), "a file is no directory")
}

// TestNewBuilderFromExisting_KeepsSourceFoldsCase: a resumed run records
// how its source compares names, as the run it resumes did (#2297).
func TestNewBuilderFromExisting_KeepsSourceFoldsCase(t *testing.T) {
	on := true
	b, err := NewBuilderFromExisting(&Manifest{UploadID: "u", SourcePath: "/src", SourceFoldsCase: &on})
	require.NoError(t, err)
	if got := b.manifest.SourceFoldsCase; assert.NotNil(t, got) {
		assert.True(t, *got)
	}
	b.SetSourceFoldsCase(nil)
	assert.Nil(t, b.manifest.SourceFoldsCase)
}
