package manifest

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// refusalCase is a restore that BatchRestore may refuse as a whole: its
// files, as one upload, or versions of a chain by chainDepth, and what is at
// its destination first.
type refusalCase struct {
	name    string
	files   []FileEntry
	there   []string // files at the destination first
	flatten bool
	policy  ExistingFilePolicy
}

// extractor is c's restore, through a client that serves nothing, so that
// a restore it doesn't refuse fails each file, and writes none.
func (c refusalCase) extractor() (*SelectiveExtractor, []string) {
	m := &Manifest{Version: ManifestVersion, SourcePath: "/src", Files: c.files}
	targets := make([]string, len(c.files))
	for i, f := range c.files {
		targets[i] = f.Path
	}
	return NewSelectiveExtractor(m, &mockS3Client{}, 0).SetFlatten(c.flatten).SetExisting(c.policy), targets
}

// destWith is a new destination holding c's files there.
func (c refusalCase) destWith(t *testing.T) string {
	t.Helper()
	dest := t.TempDir()
	for _, name := range c.there {
		require.NoError(t, os.WriteFile(filepath.Join(dest, name), []byte("there"), 0o600))
	}
	return dest
}

// names is what is in dir.
func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	return got
}

var refusalCases = []refusalCase{
	{name: "two files at one path under --flatten (#908)", flatten: true,
		files: []FileEntry{{Path: "/src/a/config.txt", S3Key: "c0", ObjectETag: "e", Mode: new(uint32(0o644))}, {Path: "/src/b/config.txt", S3Key: "c1", ObjectETag: "e", Mode: new(uint32(0o644))}}},
	{name: "two names one version holds that differ in case (#908)",
		files: []FileEntry{{Path: "/src/x.txt", S3Key: "c0", ObjectETag: "e", Mode: new(uint32(0o644))}, {Path: "/src/X.txt", S3Key: "c1", ObjectETag: "e", Mode: new(uint32(0o644))}}},
	{name: "an older version's name for a newer version's file (#1043)",
		files: []FileEntry{{Path: "/src/Readme.md", S3Key: "c0", chainDepth: 1, ObjectETag: "e", Mode: new(uint32(0o644))}, {Path: "/src/README.md", S3Key: "c1", ObjectETag: "e", Mode: new(uint32(0o644))}}},
	{name: "a file already there, under the default policy (#915)", there: []string{"ok.txt"},
		files: []FileEntry{{Path: "/src/ok.txt", S3Key: "c0", ObjectETag: "e", Mode: new(uint32(0o644))}}},
	{name: "a file already there, under --skip-existing", there: []string{"ok.txt"}, policy: ExistingSkip,
		files: []FileEntry{{Path: "/src/ok.txt", S3Key: "c0", ObjectETag: "e", Mode: new(uint32(0o644))}}},
	{name: "nothing to refuse",
		files: []FileEntry{{Path: "/src/a.txt", S3Key: "c0", ObjectETag: "e", Mode: new(uint32(0o644))}, {Path: "/src/b/c.txt", S3Key: "c1", ObjectETag: "e", Mode: new(uint32(0o644))}}},
}

// TestRestoreRefusal_AsBatchRestoreRefuses pins #2128's check of a restore
// before its Glacier retrievals are requested: it refuses a restore exactly
// as BatchRestore does before it writes anything, with the same error, on
// any destination, as each case on a destination that ignores case, or
// doesn't. It writes nothing there: no restored file, and no probe file
// left, whether it refuses or not.
func TestRestoreRefusal_AsBatchRestoreRefuses(t *testing.T) {
	refused := 0
	for _, c := range refusalCases {
		t.Run(c.name, func(t *testing.T) {
			se, targets := c.extractor()
			dest := c.destWith(t)
			before := names(t, dest)
			got := se.RestoreRefusal(t.Context(), targets, dest)
			assert.Equal(t, before, names(t, dest), "it writes nothing there")

			se, targets = c.extractor()
			_, want := se.BatchRestore(t.Context(), targets, c.destWith(t))
			if want == nil {
				assert.NoError(t, got, "BatchRestore doesn't refuse it")
				return
			}
			refused++
			assert.EqualError(t, got, want.Error(), "BatchRestore's refusal")
		})
	}
	assert.GreaterOrEqual(t, refused, 2, "--flatten's and the default policy's refusals, on every destination")
}

// TestRestoreRefusal_LeavesNoDirectoryItMade pins #2128's check of a
// destination that isn't there yet. BatchRestore creates it, and each
// missing parent, before it decides, and so does the check, which probes the
// directory as BatchRestore will. It removes each one it created, whether it
// refuses the restore or not, but none that was there already, though empty,
// and none that has something in it now.
func TestRestoreRefusal_LeavesNoDirectoryItMade(t *testing.T) {
	collide, none := refusalCases[0], refusalCases[len(refusalCases)-1]
	for _, c := range []refusalCase{collide, none} {
		t.Run(c.name, func(t *testing.T) {
			top := t.TempDir()
			se, targets := c.extractor()
			dest := filepath.Join(top, "a", "b")
			err := se.RestoreRefusal(t.Context(), targets, dest)
			if c.flatten {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Empty(t, names(t, top), "the directories it made are gone")

			empty := filepath.Join(top, "empty")
			require.NoError(t, os.Mkdir(empty, 0o700))
			se, targets = c.extractor()
			_ = se.RestoreRefusal(t.Context(), targets, empty)
			assert.DirExists(t, empty, "a directory that was there stays, though empty")
			assert.Empty(t, names(t, empty))
		})
	}

	top := t.TempDir()
	made, err := makeDestDirs(filepath.Join(top, "a", "b"))
	require.NoError(t, err)
	require.Len(t, made, 2, "a, then b")
	require.NoError(t, os.WriteFile(filepath.Join(top, "a", "b", "f.txt"), []byte("x"), 0o600))
	assert.NoError(t, removeMadeDirs(made), "one it leaves on purpose isn't a removal that failed")
	assert.FileExists(t, filepath.Join(top, "a", "b", "f.txt"), "a directory with something in it now stays, and its parents")
}

// TestRemoveMadeDirs_OnlyTheDirectoryMade pins #2128's review: the check
// removes a directory it made only while that directory is still the one
// there. On Windows, Lstat records only a directory's path, and SameFile
// read the ID of what was at that path when it was first called, at
// removal, so the check always passed: an empty directory that replaced the
// one made, or one a parent swapped for a link leads to, was removed.
func TestRemoveMadeDirs_OnlyTheDirectoryMade(t *testing.T) {
	t.Run("a directory that replaced the one made", func(t *testing.T) {
		top := t.TempDir()
		a := filepath.Join(top, "a")
		made, err := makeDestDirs(a)
		require.NoError(t, err)
		require.Len(t, made, 1)
		// Moved, not removed, so a file system that reuses a freed inode at
		// once (ext4) can't give the new directory the one made's.
		require.NoError(t, os.Rename(a, filepath.Join(top, "moved")))
		require.NoError(t, os.Mkdir(a, 0o700))
		assert.NoError(t, removeMadeDirs(made), "one it leaves on purpose isn't a removal that failed")
		assert.DirExists(t, a, "a directory it didn't make stays")
	})
	t.Run("one a parent swapped for a link leads to", func(t *testing.T) {
		top := t.TempDir()
		made, err := makeDestDirs(filepath.Join(top, "a", "b"))
		require.NoError(t, err)
		require.Len(t, made, 2)
		elsewhere := filepath.Join(top, "elsewhere")
		require.NoError(t, os.MkdirAll(filepath.Join(elsewhere, "b"), 0o700))
		require.NoError(t, os.Rename(filepath.Join(top, "a"), filepath.Join(top, "moved")))
		if err := os.Symlink(elsewhere, filepath.Join(top, "a")); err != nil {
			t.Skipf("can't make a symlink here: %v", err)
		}
		assert.NoError(t, removeMadeDirs(made), "one it leaves on purpose isn't a removal that failed")
		assert.DirExists(t, filepath.Join(elsewhere, "b"), "a directory it didn't make stays")
	})
}

// TestRestoreRefusal_ACancelledContext pins #2128's check when the restore
// is cancelled: before it looks, it touches nothing; while it looks, it
// returns ctx's error, so the restore requests no retrieval, and leaves no
// probe file, nor a directory it made. A check of the file there that
// cancels stands for a signal that comes as it looks.
func TestRestoreRefusal_ACancelledContext(t *testing.T) {
	c := refusalCases[len(refusalCases)-2] // a file there, under --skip-existing: it isn't refused
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	se, targets := c.extractor()
	top := t.TempDir()
	assert.ErrorIs(t, se.RestoreRefusal(ctx, targets, filepath.Join(top, "new")), context.Canceled)
	assert.Empty(t, names(t, top), "it made nothing")

	dest := c.destWith(t)
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	se, targets = c.extractor()
	asked := false
	se.atWrite = func(*os.Root, string) error { asked = true; cancel(); return nil }
	assert.ErrorIs(t, se.RestoreRefusal(ctx, targets, dest), context.Canceled)
	assert.True(t, asked, "the check ran, and was cancelled as it looked")
	assert.Equal(t, []string{"ok.txt"}, names(t, dest), "no probe file is left")
}
