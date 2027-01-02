//go:build windows

package manifest

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBatchRestore_AShortNameDirectoryOverOneThere pins the #2093 review's
// L1. Step 3 checked only a file's own name. A stored LONGDI~1/a.txt,
// restored where an unrelated LongDirName already is, on a volume that gave
// that directory the alias LONGDI~1, went into it: prepareParents found the
// alias by Lstat and reused it as a directory there. So a.txt was written in
// LongDirName, and under --overwrite it replaced LongDirName\a.txt. It fails
// now, and LongDirName is left as it was. Where the name opens no other
// directory, it restores.
func TestBatchRestore_AShortNameDirectoryOverOneThere(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing ExistingFilePolicy
		there    bool // LongDirName\a.txt is there before the restore
	}{
		{"a new file", ExistingRefuse, false},
		{"over a file there, with --overwrite", ExistingOverwrite, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const key = "uploads/u/shard-0/chunk-0.tar.zst"
			m := &Manifest{Version: ManifestVersion, Bucket: "b", CompressionType: "zstd", SourcePath: "/src",
				Chunks: []ChunkEntry{{ID: 0, S3Key: key}},
				Files:  []FileEntry{{Path: "/src/LONGDI~1/a.txt", Size: 128, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))}}}
			client := &mockS3Client{chunks: map[string][]byte{key: buildZstdTar(t, m.Files)}}
			dest := t.TempDir()
			dir := filepath.Join(dest, "LongDirName")
			require.NoError(t, os.Mkdir(dir, 0o755))
			if tc.there {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("the file there"), 0o600))
			}
			_, aliased := os.Stat(filepath.Join(dest, "LONGDI~1"))
			t.Logf("the destination opens LONGDI~1 as LongDirName: %v", aliased == nil)
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			stats, err := NewSelectiveExtractor(m, client, 0).SetExisting(tc.existing).BatchRestore(ctx,
				[]string{"/src/LONGDI~1/a.txt"}, dest)
			require.NoError(t, err)
			if aliased != nil {
				assert.Equal(t, int64(1), stats.Restored, "the name opens no other directory: %v", stats.Errors)
				return
			}
			assert.Equal(t, int64(0), stats.Restored, "%v", stats.Errors)
			assert.Equal(t, int64(1), stats.Failed)
			require.Len(t, stats.Errors, 1)
			t.Log(stats.Errors[0])
			assert.Contains(t, stats.Errors[0], `refusing to restore LONGDI~1/a.txt: Windows opens the directory name `+
				`"LONGDI~1" as the 8.3 short name of "LongDirName" in its directory`)
			entries, rerr := os.ReadDir(dir)
			require.NoError(t, rerr)
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			if !tc.there {
				assert.Empty(t, names, "nothing is written in LongDirName")
				return
			}
			assert.Equal(t, []string{"a.txt"}, names)
			got, rerr := os.ReadFile(filepath.Join(dir, "a.txt"))
			require.NoError(t, rerr)
			assert.Equal(t, "the file there", string(got), "the file there is kept")
		})
	}
}
