package manifest

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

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
	makes, assumed := probe()
	assert.True(t, makes)
	assert.NoError(t, assumed, "no probe failed: it asks none")
}

// TestUnwritableTargets_AShortNameOfAFileThere pins #2112. A restore fails a
// stored LONGFI~1.TXT that Windows opens as the 8.3 short name of a
// LongFileName.txt already at the destination before it fetches anything for
// it (#2071 step 3), but a restore from Glacier still requested, and paid
// for, its chunk. The targets a restore's pre-flight leaves out now include
// it, with step 3's refusal. Elsewhere, or where the volume gave
// LongFileName.txt no alias, no name opens another file, and nothing is
// refused. A destination
// that isn't there yet holds nothing to alias, and the pre-flight doesn't
// make it, nor write anything in one that is (no probe, #2112 review).
func TestUnwritableTargets_AShortNameOfAFileThere(t *testing.T) {
	// Stored files: one with no S3Key names no data (#3163), and the
	// pre-flight refuses it for that.
	m := &Manifest{Version: ManifestVersion, SourcePath: "/src", Files: []FileEntry{
		{Path: "/src/ok.txt", S3Key: "chunk-0.tar.zst"}, {Path: "/src/LONGFI~1.TXT", S3Key: "chunk-0.tar.zst"}}}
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

// TestBatchRestore_AnOldAliasUnderOverwrite pins #2112 review's Low. A
// volume where 8.3 short names were turned off after LongFileName.txt got
// its alias keeps that alias, though the probe finds the volume makes none.
// Step 3 asked only a volume the probe found makes them, so under
// --overwrite, which asks nothing of the files there, a stored LONGFI~1.TXT
// was fetched, from a chunk the pre-flight had left out (UnwritableTargets),
// and failed as the GET of a chunk still archived, not with the alias it is.
// Step 3 now asks on any Windows volume, as the pre-flight does: the file
// fails with the name of the one its alias opens, which is kept, and nothing
// is fetched for it. A chunk the client doesn't hold stands for one still
// archived, and a probe that finds no short names for the volume's. On every
// platform, a restore that holds no pair of names (step 1) asks no probe,
// so it writes no probe file at the destination.
func TestBatchRestore_AnOldAliasUnderOverwrite(t *testing.T) {
	const archived, other = "uploads/u/shard-0/chunk-0.tar.zst", "uploads/u/shard-0/chunk-1.tar.zst"
	m := &Manifest{Version: ManifestVersion, Bucket: "b", CompressionType: "zstd", SourcePath: "/src",
		Chunks: []ChunkEntry{{ID: 0, S3Key: archived}, {ID: 1, S3Key: other}},
		Files: []FileEntry{{Path: "/src/LONGFI~1.TXT", Size: 128, S3Key: archived, ObjectETag: "e", Mode: new(uint32(0o644))},
			{Path: "/src/other.txt", Size: 128, S3Key: other, ObjectETag: "e", Mode: new(uint32(0o644))}}}
	client := &mockS3Client{chunks: map[string][]byte{other: buildZstdTar(t, m.Files[1:])}}
	dest := t.TempDir()
	there := filepath.Join(dest, "LongFileName.txt")
	require.NoError(t, os.WriteFile(there, []byte("the file there"), 0o600))
	aliased := aliasOf(t, dest)
	se := NewSelectiveExtractor(m, client, 0).SetExisting(ExistingOverwrite)
	var probed int
	se.probe = func(*os.Root, string) func() (bool, error) {
		return func() (bool, error) { probed++; return false, nil }
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	stats, err := se.BatchRestore(ctx, []string{"/src/other.txt", "/src/LONGFI~1.TXT"}, dest)
	require.NoError(t, err)
	assert.Zero(t, probed, "the restore holds no pair, so it asks no probe")
	assert.Equal(t, int64(1), stats.Restored, "other.txt: %v", stats.Errors)
	assert.Equal(t, int64(1), stats.Failed)
	got, rerr := os.ReadFile(there)
	require.NoError(t, rerr)
	assert.Equal(t, "the file there", string(got), "the file there is kept")
	if !aliased {
		return // the name opens no other file, so its chunk is fetched
	}
	require.Len(t, stats.Errors, 1)
	assert.Contains(t, stats.Errors[0], refusedAsAlias)
	assert.NotContains(t, client.requestedKeys(), archived, "nothing is fetched for it")
}

// TestAliasedTarget_ADirectoryItCantList pins #2119 review, on every
// platform. In a directory the restore can open but not list, step 3 can't
// tell what a name of the 8.3 form that is there opens, so it refuses the
// file. Its refusal said Windows opens the name as another file's short
// name, which the restore doesn't know. It says now that it can't tell, as
// the write-time check does (aliasedAtWrite), with why. A name of a
// directory is said to be one, as aliasRefusal says it (#2119 review, nit).
// A listing that failed stands for the directory's.
func TestAliasedTarget_ADirectoryItCantList(t *testing.T) {
	for _, tc := range []struct {
		name, rel, want string
	}{
		{"a file's name", "LONGFI~1.TXT", `refusing to restore LONGFI~1.TXT: can't tell whether Windows opens ` +
			`"LONGFI~1.TXT" as the 8.3 short name of another file: access is denied`},
		{"a directory's name", "LONGDI~1/a.txt", `refusing to restore LONGDI~1/a.txt: can't tell whether Windows ` +
			`opens the directory name "LONGDI~1" as the 8.3 short name of another directory: access is denied`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, err := os.OpenRoot(t.TempDir())
			require.NoError(t, err)
			defer func() { _ = root.Close() }()
			require.NoError(t, root.WriteFile("LONGFI~1.TXT", []byte("x"), 0o600))
			require.NoError(t, root.Mkdir("LONGDI~1", 0o700))
			names := newDirNames(root)
			denied := errors.New("access is denied")
			names.dirs["."] = &dirListing{names: map[string]string{}, err: denied}
			err = names.aliasedTarget(tc.rel)
			require.ErrorIs(t, err, denied, "it says why")
			assert.EqualError(t, err, tc.want)
		})
	}
}
