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
// none of them: one gone since fails, unread, with ErrKeptGone, and is
// counted in KeptGone. A file there since is kept, as before, and a call
// given none decides as before. #2509 review, I1: a symlink or a directory
// at a kept file's path since fails with its own refusal (#2301), not as
// gone, as a retry can't restore it.
func TestBatchRestore_ReadsNoneOfTheKeptTargets(t *testing.T) {
	const keyA, keyB = "uploads/u/shard-0/chunk-0.tar.zst", "uploads/u/shard-0/chunk-1.tar.zst"
	m := &Manifest{Version: ManifestVersion, Bucket: "b", CompressionType: "zstd", SourcePath: "/src",
		Chunks: []ChunkEntry{{ID: 0, S3Key: keyA}, {ID: 1, S3Key: keyB}},
		Files: []FileEntry{{Path: "/src/data/a.txt", Size: 64, ChunkID: 0, S3Key: keyA},
			{Path: "/src/data/b.txt", Size: 64, ChunkID: 1, S3Key: keyB}}}
	targets := []string{"/src/data/a.txt", "/src/data/b.txt"}
	const file, symlink, dir = "file", "symlink", "directory"

	for _, tc := range []struct {
		name     string
		kept     []string // nil: SetKeptTargets isn't called
		at       string   // what is at a.txt's path when BatchRestore runs, if anything
		skipped  int64
		restored int64
		failed   int64
		keptGone int64
		reason   string // a.txt's, when it fails
		readA    bool
	}{
		{"kept, and there still", []string{targets[0]}, file, 1, 1, 0, 0, "", false},
		{"kept, and gone since", []string{targets[0]}, "", 0, 1, 1, 1, ErrKeptGone.Error(), false},
		{"kept, and a symlink there since", []string{targets[0]}, symlink, 0, 1, 1, 0, "destination path is a symlink", false},
		{"kept, and a directory there since", []string{targets[0]}, dir, 0, 1, 1, 0, "destination path is a directory", false},
		{"not kept, and there since", []string{}, file, 1, 1, 0, 0, "", false},
		{"none given, and gone", nil, "", 0, 2, 0, 0, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &mockS3Client{chunks: map[string][]byte{keyA: buildZstdTar(t, m.Files[:1]),
				keyB: buildZstdTar(t, m.Files[1:])}}
			dest := t.TempDir()
			leaf := filepath.Join(dest, "data", "a.txt")
			if tc.at != "" {
				require.NoError(t, os.Mkdir(filepath.Dir(leaf), 0o700))
			}
			switch tc.at {
			case file:
				require.NoError(t, os.WriteFile(leaf, []byte("mine"), 0o600))
			case symlink:
				elsewhere := filepath.Join(t.TempDir(), "elsewhere.txt")
				require.NoError(t, os.WriteFile(elsewhere, []byte("elsewhere"), 0o600))
				if err := os.Symlink(elsewhere, leaf); err != nil {
					t.Skipf("no symlinks here: %v", err)
				}
			case dir:
				require.NoError(t, os.Mkdir(leaf, 0o700))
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
			assert.Equal(t, tc.keptGone, stats.KeptGone, "errors: %v", stats.Errors)
			assert.Equal(t, tc.readA, slices.Contains(client.requested, keyA), "a GET of a's object: %v", client.requested)
			assert.Contains(t, client.requested, keyB)
			if tc.failed > 0 {
				require.Len(t, stats.Errors, 1)
				assert.Contains(t, stats.Errors[0], tc.reason)
				if tc.keptGone == 0 {
					assert.NotContains(t, stats.Errors[0], ErrKeptGone.Error(), "it isn't gone")
				}
			}
			switch tc.at {
			case "":
				if !tc.readA {
					assert.NoFileExists(t, leaf, "a file not read isn't written")
				}
			case file:
				got, err := os.ReadFile(leaf)
				require.NoError(t, err)
				assert.Equal(t, "mine", string(got), "the file kept is left as it was")
			case symlink:
				fi, err := os.Lstat(leaf)
				require.NoError(t, err)
				assert.Equal(t, os.ModeSymlink, fi.Mode().Type(), "what is there is left as it was")
			case dir:
				assert.DirExists(t, leaf, "what is there is left as it was")
			}
		})
	}
}
