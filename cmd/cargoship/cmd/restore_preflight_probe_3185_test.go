package cmd

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	s3pkg "github.com/scttfrdmn/cargoship/pkg/aws/s3"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestGlacierPreflight_ARefusalLeavesNoProbeThere_3185 pins the probes a
// restore that isn't a dry run asks of its destination before its pre-flight
// (#3185), so that the pre-flight selects the files the restore writes by
// the answers the restore selects them by. Each probe removes what it made
// there: a pre-flight that refuses the restore, here by --max-restore-cost,
// with a file it refuses, leaves the destination as it was, as does its dry
// run, which asks none.
func TestGlacierPreflight_ARefusalLeavesNoProbeThere_3185(t *testing.T) {
	const chunk = "uploads/u1/shard-0/chunk-0.tar.zst"
	m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "u1", Bucket: "b", SourcePath: "/src",
		CompressionType: "zstd", Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: chunk}},
		Files: []manifest.FileEntry{
			{Path: "/src/Readme.md", Size: 1 << 20, S3Key: chunk, ChunkID: 0},
			{Path: "/src/gone.txt", Size: 1}, // no object (#3163): the pre-flight refuses it
		}}
	targets := []string{"/src/Readme.md", "/src/gone.txt"}
	for _, dryRun := range []bool{false, true} {
		dest := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dest, "kept.txt"), []byte("cargoship-test 3185"), 0o600))
		before, err := os.ReadDir(dest)
		require.NoError(t, err)
		gr := s3pkg.NewGlacierRestorer(&frozenS3{}, 0)
		run := restoreRun{se: manifest.NewSelectiveExtractor(m, nil, 0).SetNewestNameWins(true), targets: targets,
			destDir: dest, dryRun: dryRun}
		_, err = glacierPreflight(context.Background(), io.Discard, gr, "b", run, s3pkg.RestoreTierStandard, 0.000001)
		require.ErrorContains(t, err, "exceeds --max-restore-cost", "dry run %v", dryRun)
		after, err := os.ReadDir(dest)
		require.NoError(t, err)
		assert.Equal(t, names3185(before), names3185(after), "dry run %v: the probes left nothing there", dryRun)
	}
}

// names3185 is the names of entries.
func names3185(entries []os.DirEntry) []string {
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name()
	}
	return names
}
