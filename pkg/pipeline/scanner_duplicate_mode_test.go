package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestFilterDuplicates_RecordsTheDuplicatesOwnMode pins #1431's write half: a
// dedup duplicate's manifest entry records its own mode, so restore (#1510)
// gives a 0600 duplicate of a 0644 file 0600, not the original's 0644.
func TestFilterDuplicates_RecordsTheDuplicatesOwnMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no Unix permission bits to record")
	}
	dir := t.TempDir()
	content := []byte("cargoship-test duplicate mode\n")
	orig, dup := filepath.Join(dir, "a.txt"), filepath.Join(dir, "b_secret.txt")
	require.NoError(t, os.WriteFile(orig, content, 0o644))
	require.NoError(t, os.WriteFile(dup, content, 0o600))
	require.NoError(t, os.Chmod(orig, 0o644)) // the umask can't narrow it
	require.NoError(t, os.Chmod(dup, 0o600))

	b, err := manifest.NewBuilder("20261204-dupmode", dir, "b", "p", "us-east-1")
	require.NoError(t, err)
	s := &ScannerStage{pipeline: &Pipeline{dedupIndex: manifest.NewFileDeduplicationIndex(), manifestBuilder: b}}
	files := []chunking.File{
		{Path: orig, Size: int64(len(content))},
		{Path: dup, Size: int64(len(content))},
	}
	unique := s.filterDuplicates(context.Background(), files)
	require.Len(t, unique, 1, "the second file is a duplicate")

	var entry *manifest.FileEntry
	for i, f := range b.Build().Files {
		if f.Path == dup {
			entry = &b.Build().Files[i]
		}
	}
	require.NotNil(t, entry, "the duplicate is in the manifest")
	require.True(t, entry.IsDuplicate)
	mode, ok := entry.RecordedMode()
	require.True(t, ok, "the duplicate records no mode, so restore gives it the original's")
	require.Equal(t, uint32(0o600), mode)
}
