package manifest

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBatchRestore_ReadsNoneOfTheKeptTargets pins #2475: a job's download
// judges the objects it reads before any GET, but for those only the files
// --skip-existing keeps need (SkippedTargets), and BatchRestore decided again
// which it keeps. A kept file gone in between was restored, from an object
// nothing judged. Given the targets kept then (SetKeptTargets), it reads
// none of them: one gone since fails, unread, with ErrKeptGone. A file there
// since is kept, as before, and a call given none decides as before.
func TestBatchRestore_ReadsNoneOfTheKeptTargets(t *testing.T) {
	const keyA, keyB = "uploads/u/shard-0/chunk-0.tar.zst", "uploads/u/shard-0/chunk-1.tar.zst"
	m := &Manifest{Version: ManifestVersion, Bucket: "b", CompressionType: "zstd", SourcePath: "/src",
		Chunks: []ChunkEntry{{ID: 0, S3Key: keyA}, {ID: 1, S3Key: keyB}},
		Files: []FileEntry{{Path: "/src/data/a.txt", Size: 64, ChunkID: 0, S3Key: keyA},
			{Path: "/src/data/b.txt", Size: 64, ChunkID: 1, S3Key: keyB}}}
	targets := []string{"/src/data/a.txt", "/src/data/b.txt"}

	for _, tc := range []struct {
		name     string
		kept     []string // nil: SetKeptTargets isn't called
		there    bool     // a.txt is at the destination when BatchRestore runs
		skipped  int64
		restored int64
		failed   int64
		readA    bool
	}{
		{"kept, and there still", []string{targets[0]}, true, 1, 1, 0, false},
		{"kept, and gone since", []string{targets[0]}, false, 0, 1, 1, false},
		{"not kept, and there since", []string{}, true, 1, 1, 0, false},
		{"none given, and gone", nil, false, 0, 2, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &mockS3Client{chunks: map[string][]byte{keyA: buildZstdTar(t, m.Files[:1]),
				keyB: buildZstdTar(t, m.Files[1:])}}
			dest := t.TempDir()
			leaf := filepath.Join(dest, "data", "a.txt")
			if tc.there {
				require.NoError(t, os.Mkdir(filepath.Dir(leaf), 0o700))
				require.NoError(t, os.WriteFile(leaf, []byte("mine"), 0o600))
			}
			se := NewSelectiveExtractor(m, client, 0).SetExisting(ExistingSkip)
			if tc.kept != nil {
				se.SetKeptTargets(tc.kept)
			}

			stats, err := se.BatchRestore(restoreCtx(t), targets, dest)
			require.NoError(t, err)
			assert.Equal(t, tc.skipped, stats.Skipped)
			assert.Equal(t, tc.restored, stats.Restored, "errors: %v", stats.Errors)
			assert.Equal(t, tc.failed, stats.Failed, "errors: %v", stats.Errors)
			assert.Equal(t, tc.readA, slices.Contains(client.requested, keyA), "a GET of a's object: %v", client.requested)
			assert.Contains(t, client.requested, keyB)
			if tc.failed > 0 {
				assert.Equal(t, []string{targets[0] + ": " + ErrKeptGone.Error()}, stats.Errors)
				assert.NoFileExists(t, leaf)
			}
			if tc.there {
				got, err := os.ReadFile(leaf)
				require.NoError(t, err)
				assert.Equal(t, "mine", string(got), "the file kept is left as it was")
			}
		})
	}
}
