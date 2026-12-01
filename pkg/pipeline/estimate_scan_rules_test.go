package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dotfileTree writes a source tree whose files are mostly dotfiles and files
// under dot-directories, the shape of a checkout with .git, and returns its
// root and the relative paths of its regular files.
func dotfileTree(t *testing.T) (string, []string) {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"a.txt":                  "cargoship-test a\n",
		".env":                   "cargoship-test env\n",
		".git/config":            "cargoship-test git config\n",
		".git/HEAD":              "ref: refs/heads/main\n",
		".git/objects/ab/cdef01": "cargoship-test object\n",
		".cache/data.bin":        "cargoship-test cache\n",
	}
	var rels []string
	for rel, body := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
		require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
		rels = append(rels, rel)
	}
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Symlink(filepath.Join(root, "a.txt"), filepath.Join(root, ".link")))
	}
	sort.Strings(rels)
	return root, rels
}

// TestEstimateWorkload_CountsWhatTheScannerStores pins #1283. The estimate
// skipped dotfiles, which the scanner stores, so a tree with a .git directory
// was under-counted: the "Files: N" banner, the shard count and the
// direct-mode choice all saw fewer files and bytes than the upload stored.
func TestEstimateWorkload_CountsWhatTheScannerStores(t *testing.T) {
	root, rels := dotfileTree(t)

	var scanned []string
	var scanErr error
	_ = captureStderr(t, func() {
		output := make(chan *Job, 10)
		s, err := NewScannerStage(&ScannerConfig{RootPath: root, Workers: 2}, output, nil)
		require.NoError(t, err)
		require.NoError(t, s.Start(context.Background()))
		for job := range output {
			for _, f := range job.Chunk.Files {
				rel, err := filepath.Rel(root, filepath.FromSlash(f.Path))
				require.NoError(t, err)
				scanned = append(scanned, filepath.ToSlash(rel))
			}
		}
		require.NoError(t, s.Stop())
		scanErr = s.Error()
	})
	require.NoError(t, scanErr)
	sort.Strings(scanned)
	require.Equal(t, rels, scanned, "the scanner stores dotfiles and files under dot-directories")

	var wantSize int64
	for _, rel := range rels {
		fi, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
		require.NoError(t, err)
		wantSize += fi.Size()
	}
	count, size, err := EstimateWorkload(context.Background(), root)
	require.NoError(t, err)
	assert.Equal(t, int64(len(rels)), count, "the estimate must count what the scanner stores")
	assert.Equal(t, wantSize, size)
}

// TestShardCalculator_SamplesOnlyStoredFiles: the compression sampler opened
// whatever the walk handed it except directories, so a FIFO it sampled blocked
// the open until a writer appeared, and an upload with the automatic shard
// count hung before it started (#1283; the scanner's half was #1010).
func TestShardCalculator_SamplesOnlyStoredFiles(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "a.txt"), []byte("cargoship-test a\n"), 0o600))
	makeFIFO(t, filepath.Join(root, "0pipe")) // walked before a.txt
	var err error
	withDeadline(t, 15*time.Second, "CalculateOptimalShardCount", func() {
		_, err = NewAdaptiveShardCalculator().CalculateOptimalShardCount(context.Background(), root)
	})
	require.NoError(t, err)
}
