package manifest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// blocked2193 is an upload of /src/data/a.txt and /src/data/b.txt in one
// zstd chunk, and an S3 client that serves it and records each GET.
func blocked2193(t *testing.T) (*Manifest, *mockS3Client, []string) {
	t.Helper()
	const key = "uploads/u/shard-0/chunk-0.tar.zst"
	m := &Manifest{Version: ManifestVersion, Bucket: "b", CompressionType: "zstd", SourcePath: "/src",
		Chunks: []ChunkEntry{{ID: 0, S3Key: key}},
		Files: []FileEntry{{Path: "/src/data/a.txt", Size: 64, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))},
			{Path: "/src/data/b.txt", Size: 64, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))}}}
	return m, &mockS3Client{chunks: map[string][]byte{key: buildZstdTar(t, m.Files)}},
		[]string{"/src/data/a.txt", "/src/data/b.txt"}
}

// symlinkOrSkip makes link a symbolic link to target, or skips the test
// where the OS won't (Windows without the privilege).
func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("can't make a symbolic link here: %v", err)
	}
}

// blockedCases2193 are destinations that refuse a write of data/a.txt and
// data/b.txt as the restore makes it (prepareParents, createAtomic), each
// with the clause the restore gives for each file, and the policy under
// which it refuses it.
var blockedCases2193 = []struct {
	name      string
	overwrite bool
	setup     func(t *testing.T, dest string)
	clause    func(rel string) string
}{
	{"parent is a regular file", false, func(t *testing.T, dest string) {
		require.NoError(t, os.WriteFile(filepath.Join(dest, "data"), []byte("a file"), 0o600))
	}, func(string) string { return "refusing to restore under data: path component is not a directory" }},
	{"parent is a symlink inside the destination", false, func(t *testing.T, dest string) {
		require.NoError(t, os.Mkdir(filepath.Join(dest, "real"), 0o700))
		symlinkOrSkip(t, "real", filepath.Join(dest, "data"))
	}, func(string) string { return "refusing to restore under data: path component is a symlink" }},
	{"parent is a symlink out of the destination", false, func(t *testing.T, dest string) {
		symlinkOrSkip(t, t.TempDir(), filepath.Join(dest, "data"))
	}, func(string) string { return "refusing to restore under data: path component is a symlink" }},
	{"leaf is a symlink, under --overwrite", true, func(t *testing.T, dest string) {
		elsewhere := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(dest, "data"), 0o700))
		for _, name := range []string{"a.txt", "b.txt"} {
			require.NoError(t, os.WriteFile(filepath.Join(elsewhere, name), []byte("theirs"), 0o600))
			symlinkOrSkip(t, filepath.Join(elsewhere, name), filepath.Join(dest, "data", name))
		}
	}, func(rel string) string { return "refusing to restore " + rel + ": destination path is a symlink" }},
	{"leaf is a directory, under --overwrite", true, func(t *testing.T, dest string) {
		require.NoError(t, os.MkdirAll(filepath.Join(dest, "data", "a.txt"), 0o700))
		require.NoError(t, os.MkdirAll(filepath.Join(dest, "data", "b.txt"), 0o700))
	}, func(rel string) string { return "refusing to restore " + rel + ": destination path is a directory" }},
}

// TestUnwritableTargets_RefusesWhatTheDestinationBlocks pins #2193: the
// pre-flight a Glacier restore takes before it requests a retrieval passed
// targets the restore then failed one by one, after the paid retrieval: a
// parent component that is a regular file or a symlink, inside the
// destination or out of it, and under --overwrite a leaf that is a symlink.
// Each is refused now, with the restore's own message, so its chunk isn't
// requested. A leaf that is a directory, under --overwrite, failed only once
// the file was written, as its rename over the directory failed.
func TestUnwritableTargets_RefusesWhatTheDestinationBlocks(t *testing.T) {
	for _, tc := range blockedCases2193 {
		t.Run(tc.name, func(t *testing.T) {
			m, _, targets := blocked2193(t)
			dest := t.TempDir()
			tc.setup(t, dest)
			se := NewSelectiveExtractor(m, nil, 0)
			if tc.overwrite {
				se.SetExisting(ExistingOverwrite)
			}
			got := se.UnwritableTargets(targets, dest)
			require.Len(t, got, 2, "each file is refused: %v", got)
			for i, r := range got {
				assert.Equal(t, targets[i], r.Target)
				assert.Equal(t, targets[i], r.Path)
				rel := strings.TrimPrefix(targets[i], "/src/")
				assert.Equal(t, targets[i]+": "+tc.clause(rel), r.Err.Error())
			}
		})
	}
}

// TestBatchRestore_FailsWhatTheDestinationBlocksBeforeFetching pins #2193 at
// the restore: each file the pre-flight refuses fails before anything is
// fetched for it, with the pre-flight's refusal, as one it left out of the
// retrieval would otherwise fail its GET. The destination is left as it was.
func TestBatchRestore_FailsWhatTheDestinationBlocksBeforeFetching(t *testing.T) {
	for _, tc := range blockedCases2193 {
		t.Run(tc.name, func(t *testing.T) {
			m, client, targets := blocked2193(t)
			dest := t.TempDir()
			tc.setup(t, dest)
			se := NewSelectiveExtractor(m, client, 0)
			if tc.overwrite {
				se.SetExisting(ExistingOverwrite)
			}
			want := make([]string, len(targets))
			for i, r := range se.UnwritableTargets(targets, dest) {
				want[i] = r.Err.Error()
			}
			stats, err := se.BatchRestore(restoreCtx(t), targets, dest)
			require.NoError(t, err)
			assert.Equal(t, int64(0), stats.Restored)
			assert.Equal(t, int64(2), stats.Failed)
			assert.Empty(t, client.requestedKeys(), "nothing is fetched for a file that can't be written")
			for i, target := range targets {
				rel := strings.TrimPrefix(target, "/src/")
				assert.Contains(t, stats.Errors, target+": "+tc.clause(rel), "the restore's reason for %s", target)
				assert.Equal(t, target+": "+tc.clause(rel), want[i], "the pre-flight's, the same")
			}
		})
	}
}

// TestUnwritableTargets_KeepsWhatTheRestoreWrites: a destination whose
// directories are ordinary ones, or not there yet, refuses nothing. By
// default a file already there is the existing-file policy's (#915), which
// refuses the whole restore, so a directory at a file's path isn't refused
// here. Under --skip-existing it is (#2301,
// TestSkipExisting_RefusesWhatIsNotARegularFile).
func TestUnwritableTargets_KeepsWhatTheRestoreWrites(t *testing.T) {
	m, _, targets := blocked2193(t)
	t.Run("no destination yet", func(t *testing.T) {
		assert.Empty(t, NewSelectiveExtractor(m, nil, 0).UnwritableTargets(targets, filepath.Join(t.TempDir(), "new")))
	})
	t.Run("an ordinary directory", func(t *testing.T) {
		dest := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(dest, "data"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dest, "data", "a.txt"), []byte("old"), 0o600))
		se := NewSelectiveExtractor(m, nil, 0).SetExisting(ExistingOverwrite)
		assert.Empty(t, se.UnwritableTargets(targets, dest), "--overwrite replaces a file")
	})
	t.Run("a directory at a file's path, by default", func(t *testing.T) {
		dest := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dest, "data", "a.txt"), 0o700))
		se := NewSelectiveExtractor(m, nil, 0).SetExisting(ExistingRefuse)
		assert.Empty(t, se.UnwritableTargets(targets, dest))
	})
}
