//go:build darwin || linux

package manifest

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tempsIn2533 is the restore temporary files in dir.
func tempsIn2533(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var temps []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), restoreTempPrefix) {
			temps = append(temps, e.Name())
		}
	}
	return temps
}

// TestRestore_NamesATemporaryFileItCouldntRemove pins #2533. A restore
// writes each file to a temporary file beside it and renames that into
// place. In a directory that lets a file be made and none be removed
// (noRemoval2490: under an ACL on macOS, append-only on Linux, which the CI
// job that makes such directories with sudo runs it in), the rename fails,
// and so does the remove of the temporary file after it: the file's bytes were left there, under a
// .cargoship-restore-<hex>.tmp name, and only the file's own failure was
// said. Its failure names the temporary file now, where it is, why it is
// left, and when it can be deleted, as #2523 names a probe it couldn't
// remove.
func TestRestore_NamesATemporaryFileItCouldntRemove(t *testing.T) {
	t.Run("a write", func(t *testing.T) {
		dest, reason := noRemoval2490(t, "temp-write")
		root, err := os.OpenRoot(dest)
		require.NoError(t, err)
		t.Cleanup(func() { _ = root.Close() })

		err = writeContained(root, "x.txt", []byte("cargoship-test 2533 write\n"), 0o644)
		require.Error(t, err, "the rename is refused")
		left := tempsIn2533(t, dest)
		require.Len(t, left, 1, "the temporary file is left: %v", err)
		assert.ErrorContains(t, err, fmt.Sprintf("its temporary file %q, which holds what was written of it, is left "+
			"there, as it couldn't be removed (%s): %s", filepath.Join(dest, left[0]), reason, deleteLeftOnce))
	})

	t.Run("a restore", func(t *testing.T) {
		const key = "backups/uploads/20260909-frame/shard-0/chunk-0.tar.zst"
		a := framedFile{"a.txt", bytes.Repeat([]byte("cargoship-test 2533 restore|"), 64)}
		m := framedManifest(key, []framedFile{a}, nil, nil)
		m.ChecksumAlgorithm = ChecksumAlgorithmSHA256
		m.Files[0].Checksum = sha256hex(a.content)
		client := &rangeDownloader{object: plainTarZst(t, []framedFile{a}), honorRange: true}
		dest, _ := noRemoval2490(t, "temp-restore")

		stats, err := NewSelectiveExtractor(m, client, 0).BatchRestore(restoreCtx(t), []string{a.name}, dest)
		require.NoError(t, err)
		assert.Equal(t, int64(1), stats.Failed)
		left := tempsIn2533(t, dest)
		require.Len(t, left, 1, "the temporary file is left: %v", stats.Errors)
		assert.Contains(t, strings.Join(stats.Errors, "\n"),
			fmt.Sprintf("its temporary file %q", filepath.Join(dest, left[0])), "the failure names it")
	})
}
