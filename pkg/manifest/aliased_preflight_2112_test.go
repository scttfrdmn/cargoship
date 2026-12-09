package manifest

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAssumedShortNames pins the pre-flight's answer in place of the probe
// (#2112 review): yes on Windows, with nothing written to find out, and
// nothing asked elsewhere, as a restore there asks nothing.
func TestAssumedShortNames(t *testing.T) {
	probe := assumedShortNames()
	if runtime.GOOS != "windows" {
		assert.Nil(t, probe)
		return
	}
	require.NotNil(t, probe)
	assert.True(t, probe())
}

// TestUnwritableTargets_AShortNameOfAFileThere pins #2112. A restore fails a
// stored LONGFI~1.TXT that Windows opens as the 8.3 short name of a
// LongFileName.txt already at the destination before it fetches anything for
// it (#2071 step 3), but a restore from Glacier still requested, and paid
// for, its chunk. The targets a restore's pre-flight leaves out now include
// it, with step 3's refusal. Elsewhere, or on a volume that makes no short
// names, no name opens another file, and nothing is refused. A destination
// that isn't there yet holds nothing to alias, and the pre-flight doesn't
// make it, nor write anything in one that is (no probe, #2112 review).
func TestUnwritableTargets_AShortNameOfAFileThere(t *testing.T) {
	m := &Manifest{Version: ManifestVersion, SourcePath: "/src", Files: []FileEntry{{Path: "/src/ok.txt"},
		{Path: "/src/LONGFI~1.TXT"}}}
	se := NewSelectiveExtractor(m, &mockS3Client{}, 0)
	targets := []string{"/src/ok.txt", "/src/LONGFI~1.TXT"}

	missing := filepath.Join(t.TempDir(), "new")
	assert.Empty(t, se.UnwritableTargets(targets, missing), "nothing is there to alias")
	_, err := os.Stat(missing)
	assert.True(t, errors.Is(err, fs.ErrNotExist), "the pre-flight makes no destination: %v", err)

	dest := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dest, "LongFileName.txt"), []byte("kept"), 0o600))
	got := se.UnwritableTargets(targets, dest)
	if _, err := os.Lstat(filepath.Join(dest, "LONGFI~1.TXT")); err != nil {
		assert.Empty(t, got, "no name opens another file here")
		return
	}
	require.Len(t, got, 1, "%v", got)
	assert.Equal(t, "/src/LONGFI~1.TXT", got[0].Target)
	assert.Equal(t, "/src/LONGFI~1.TXT", got[0].Path)
	assert.ErrorContains(t, got[0].Err, `refusing to restore LONGFI~1.TXT: Windows opens that name as the 8.3 short `+
		`name of "LongFileName.txt" in its directory, which the restore would replace`)
	entries, err := os.ReadDir(dest)
	require.NoError(t, err)
	require.Len(t, entries, 1, "nothing is written there")
	assert.Equal(t, "LongFileName.txt", entries[0].Name())
}
