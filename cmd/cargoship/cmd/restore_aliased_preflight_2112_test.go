package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestGlacierPreflight_AShortNameOfAFileThere pins #2112 end to end, through
// the checks a restore makes (SelectiveExtractor.UnwritableTargets). c0
// holds only LONGFI~1.TXT, which a Windows volume that makes short names
// opens as the LongFileName.txt already at the destination, so the restore
// fails it before it fetches anything for it (#2071 step 3). Its chunk isn't
// retrieved, and a restore left waiting on its retrievals names it with
// step 3's reason. Elsewhere, or where the volume gave LongFileName.txt no
// alias, it opens nothing, so both chunks are retrieved.
func TestGlacierPreflight_AShortNameOfAFileThere(t *testing.T) {
	m := &manifest.Manifest{Version: manifest.ManifestVersion, Bucket: "b", SourcePath: "/src",
		Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: "c0.tar.zst"}, {ID: 1, S3Key: "c1.tar.zst"}},
		Files: []manifest.FileEntry{
			{Path: "/src/LONGFI~1.TXT", Size: 1, ChunkID: 0, S3Key: "c0.tar.zst"},
			{Path: "/src/ok.txt", Size: 1, ChunkID: 1, S3Key: "c1.tar.zst"},
		}}
	se := manifest.NewSelectiveExtractor(m, nil, 0).SetFlatten(false)
	dest := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dest, "LongFileName.txt"), []byte("kept"), 0o600))

	plan, requested, out := preflightOf(t, &retrievalsS3{}, restoreRun{se: se,
		targets: []string{"/src/LONGFI~1.TXT", "/src/ok.txt"}, destDir: dest})
	if _, err := os.Lstat(filepath.Join(dest, "LONGFI~1.TXT")); err != nil {
		assert.Empty(t, plan.refused)
		assert.Equal(t, []string{"c0.tar.zst", "c1.tar.zst"}, requested)
		return
	}
	assert.Equal(t, []string{"c1.tar.zst"}, requested, "%s", out)
	require.Len(t, plan.refused, 1)
	assert.Equal(t, "/src/LONGFI~1.TXT", plan.refused[0].Path)
	assert.Contains(t, out, "1 file(s) will fail, so nothing is requested or fetched for them:\n")
	assert.Contains(t, out, `refusing to restore LONGFI~1.TXT: Windows opens that name as the 8.3 short name of `+
		`"LongFileName.txt" in its directory, which the restore would replace`)
	kept, err := os.ReadFile(filepath.Join(dest, "LongFileName.txt"))
	require.NoError(t, err)
	assert.Equal(t, "kept", string(kept))
}
