package manifest

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// createsAt reports whether a destination can create name, a slash path
// relative to it, through an os.Root, its directories as a restore makes
// them (prepareParents). Unlike creates, a directory it can't make is a no.
func createsAt(t *testing.T, name string) bool {
	t.Helper()
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	if prepareParents(root, name) != nil {
		return false
	}
	return root.WriteFile(filepath.FromSlash(name), []byte("cargoship-test 2072"), 0o600) == nil
}

// unwritable2072 are names a Linux or macOS source can hold that Windows
// can't create, and the reason the restore gives for each there. pinned is
// whether every Windows can't: one that some can (aux.c, since Windows 11)
// is asked of the destination only.
var unwritable2072 = []struct {
	name, path, reason string
	dir, pinned        bool
}{
	{"a directory's trailing space", "d /f.txt", `the directory name "d " ends in " ": Windows makes it as "d", ` +
		`but looks for a file under it in "d "`, true, true},
	// #2092 review, L2: as do a directory's dots, and a space and a dot.
	{"a directory's trailing dots", "d../f.txt", `the directory name "d.." ends in "..": Windows makes it as "d", ` +
		`but looks for a file under it in "d.."`, true, true},
	{"a directory's space and dot", "d ./f.txt", `the directory name "d ." ends in " .": Windows makes it as "d", ` +
		`but looks for a file under it in "d "`, true, true},
	// #2092 review, L1: a backslash restored as a separator, a/b.txt.
	{"a backslash", `a\b.txt`, `the file name "a\\b.txt" holds a backslash, which Windows reads as a separator ` +
		`between names`, false, true},
	{"a backslash in a directory", `x\y/f.txt`, `the directory name "x\\y" holds a backslash, which Windows reads ` +
		`as a separator between names`, true, true},
	{"a device name", "CON", `the file name "CON" is one Windows reserves for a device`, false, true},
	{"a device name as a directory", "nul/f.txt", `the directory name "nul" is one Windows reserves for a device`,
		true, true},
	{"a device name with an extension", "aux.c", `the file name "aux.c" is one Windows reserves for a device`,
		false, false},
	// #2092 review, L3.
	{"a superscript port", "COM¹", `the file name "COM¹" is one Windows reserves for a device`, false, true},
	{"a console", "CONIN$", `the file name "CONIN$" is one Windows reserves for a device`, false, true},
	{"a device name and a space", "CON ", `the file name "CON " is one Windows reserves for a device`, false, true},
	{"a colon", "a:b.txt", `the file name "a:b.txt" holds a colon, which Windows reads as a drive or a stream`,
		false, true},
	{"a question mark", "a?b.txt", `the file name "a?b.txt" holds '?', which Windows doesn't allow in a name`,
		false, true},
	{"an asterisk in a directory", "x*y/f.txt", `the directory name "x*y" holds '*', which Windows doesn't allow in ` +
		`a name`, true, true},
	{"a control character", "a\x01b.txt", `the file name "a\x01b.txt" holds a control character (U+0001), which ` +
		`Windows doesn't allow in a name`, false, true},
}

// TestBatchRestore_ANameWindowsCantCreateSaysWhy pins #2072. On Windows such
// a name failed partway, with an error that didn't say why: a directory whose
// name ends in a space was made without it, and the open of the file's
// temporary name under it failed ("open d \.cargoship-restore-<hex>.tmp: The
// system cannot find the path specified"); a device name or a colon failed
// with os.Root's "path escapes from parent". Each is refused now before
// anything is written for it, with the rule it breaks and a way to restore
// it. The other files restore: found as a chunk's stream wrote it, it
// stopped the stream, and failed the files after it in the chunk too, so it
// is stored first here. Wherever the destination can create the name, both
// restore.
func TestBatchRestore_ANameWindowsCantCreateSaysWhy(t *testing.T) {
	for _, c := range unwritable2072 {
		t.Run(c.name, func(t *testing.T) {
			const key = "uploads/u/shard-0/chunk-0.tar.zst"
			bad := "/src/" + c.path
			m := &Manifest{Version: ManifestVersion, Bucket: "b", CompressionType: "zstd", SourcePath: "/src",
				Chunks: []ChunkEntry{{ID: 0, S3Key: key}},
				Files:  []FileEntry{{Path: bad, Size: 128, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))}, {Path: "/src/ok.txt", Size: 128, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))}}}
			client := &mockS3Client{chunks: map[string][]byte{key: buildZstdTar(t, m.Files)}}
			creatable := createsAt(t, c.path)
			if runtime.GOOS == "windows" && c.pinned {
				require.False(t, creatable, "whether Windows creates %q", c.path)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			dest := t.TempDir()
			// restore and download have --flatten, so they set it either way.
			stats, err := NewSelectiveExtractor(m, client, 0).SetFlatten(false).
				BatchRestore(ctx, []string{"/src/ok.txt", bad}, dest)
			require.NoError(t, err)
			if creatable {
				assert.Equal(t, int64(2), stats.Restored, "a destination that creates it restores it: %v", stats.Errors)
				return
			}
			assert.Equal(t, int64(1), stats.Restored, "the other file restores: %v", stats.Errors)
			assert.Equal(t, int64(1), stats.Failed)
			require.Len(t, stats.Errors, 1)
			why := stats.Errors[0]
			t.Log(why)
			assert.Contains(t, why, "Windows can't create it: "+c.reason)
			how := "; restore it on Linux or macOS"
			if c.dir {
				how = "; restore it with --flatten, which leaves its directories out, or on Linux or macOS"
			}
			assert.Contains(t, why, how)
			assert.NotContains(t, why, restoreTempPrefix, "the reason, not a temporary file's error")
			assert.NotContains(t, why, "path escapes")
			entries, rerr := os.ReadDir(dest)
			require.NoError(t, rerr)
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			assert.Equal(t, []string{"ok.txt"}, names, "nothing is written for the name refused")

			// #2092 review, nit: shell and browse, which have no --flatten,
			// don't set it, and aren't offered it.
			stats, err = NewSelectiveExtractor(m, client, 0).BatchRestore(ctx, []string{bad}, t.TempDir())
			require.NoError(t, err)
			require.Len(t, stats.Errors, 1)
			assert.Contains(t, stats.Errors[0], "; restore it on Linux or macOS")
			assert.NotContains(t, stats.Errors[0], "--flatten")

			if !c.dir {
				return
			}
			// --flatten leaves the directory out, so the file restores.
			flat := t.TempDir()
			stats, err = NewSelectiveExtractor(m, client, 0).SetFlatten(true).BatchRestore(ctx, []string{bad}, flat)
			require.NoError(t, err)
			assert.Equal(t, int64(1), stats.Restored, "with --flatten: %v", stats.Errors)
		})
	}
}
