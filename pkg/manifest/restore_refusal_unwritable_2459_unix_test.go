//go:build linux || darwin

package manifest

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lockedDest2459 is a destination that is there and can't be written to,
// holding sub, a directory that can be, and kept.txt, a file.
func lockedDest2459(t *testing.T) (dest, sub string) {
	t.Helper()
	dest = filepath.Join(t.TempDir(), "locked")
	require.NoError(t, os.Mkdir(dest, 0o700))
	sub = filepath.Join(dest, "sub")
	require.NoError(t, os.Mkdir(sub, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dest, "kept.txt"), []byte("there"), 0o600))
	require.NoError(t, os.Chmod(dest, 0o500))
	t.Cleanup(func() { _ = os.Chmod(dest, 0o700) })
	return dest, sub
}

// TestRestoreRefusal_RefusesADestinationItCantWriteIn pins #2459.
// RestoreRefusal, which a restore asks before it requests a Glacier
// retrieval, made only a destination that isn't there (#2128), so one that
// is there and can't be written to passed: the retrieval was requested and
// paid for, and the job's download then failed every file. It now refuses
// a restore whose files are written in a directory that can't be written
// to, or in one it makes there, by trying as the restore does, and leaves
// nothing. Files written only in a directory under it that can be, or none,
// as --skip-existing keeps every file, aren't refused.
func TestRestoreRefusal_RefusesADestinationItCantWriteIn(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes in a directory without write permission")
	}
	for _, tc := range []struct {
		name   string
		files  []FileEntry
		policy ExistingFilePolicy
		says   string // {dest} is the destination; "" for no refusal
	}{
		{"files in it", []FileEntry{{Path: "/src/a.txt", S3Key: "c0", ObjectETag: "e", Mode: new(uint32(0o644))}, {Path: "/src/sub/b.txt", S3Key: "c1", ObjectETag: "e", Mode: new(uint32(0o644))}}, 0,
			"write in destination directory {dest}: permission denied"},
		{"a directory the restore makes in it", []FileEntry{{Path: "/src/new/a.txt", S3Key: "c0", ObjectETag: "e", Mode: new(uint32(0o644))}}, 0,
			"create destination directory: mkdir {dest}/new: permission denied"},
		{"files only in a directory under it that can be written to",
			[]FileEntry{{Path: "/src/sub/a.txt", S3Key: "c0", ObjectETag: "e", Mode: new(uint32(0o644))}, {Path: "/src/sub/deeper/b.txt", S3Key: "c1", ObjectETag: "e", Mode: new(uint32(0o644))}}, 0, ""},
		{"files it keeps, under --skip-existing", []FileEntry{{Path: "/src/kept.txt", S3Key: "c0", ObjectETag: "e", Mode: new(uint32(0o644))}}, ExistingSkip, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dest, sub := lockedDest2459(t)
			before, beforeSub := names(t, dest), names(t, sub)
			c := refusalCase{files: tc.files, policy: tc.policy}
			se, targets := c.extractor()
			err := se.RestoreRefusal(t.Context(), targets, dest)
			assert.Equal(t, before, names(t, dest), "it leaves nothing")
			assert.Equal(t, beforeSub, names(t, sub), "it leaves nothing")
			if tc.says == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.EqualError(t, err, strings.ReplaceAll(tc.says, "{dest}", dest))
			assert.ErrorIs(t, err, fs.ErrPermission)
		})
	}
}

// TestDryRunRetrievalRefusal_SaysTheRestoreCantWriteThere pins #2459's dry
// run. A dry run writes nothing at the destination (#2112), so it asks of
// each directory the restore writes files in, or makes one in, the check
// canMakeIn makes, as for a destination that isn't there (#2146). Where
// that check is the kernel's own, Linux's faccessat2, the refusal is
// RestoreRefusal's; elsewhere it is one the restore may make, as an ACL can
// let it write where the check says it can't. DryRunRefusal, of a restore
// that requests no retrieval, which isn't refused for it, says nothing.
func TestDryRunRetrievalRefusal_SaysTheRestoreCantWriteThere(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes in a directory without write permission")
	}
	for _, tc := range []struct {
		name  string
		files []FileEntry
		ifs   string // what a refusal the restore may make is made for; "" for no refusal
	}{
		{"files in it", []FileEntry{{Path: "/src/a.txt", S3Key: "c0", ObjectETag: "e", Mode: new(uint32(0o644))}}, writeIf},
		{"a directory the restore makes in it", []FileEntry{{Path: "/src/new/a.txt", S3Key: "c0", ObjectETag: "e", Mode: new(uint32(0o644))}}, mkdirIf},
		{"files only in a directory under it that can be written to", []FileEntry{{Path: "/src/sub/a.txt", S3Key: "c0", ObjectETag: "e", Mode: new(uint32(0o644))}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dest, _ := lockedDest2459(t)
			before := names(t, dest)
			definite := mkdirCheckIsDefinite(t, dest)
			c := refusalCase{files: tc.files}
			se, targets := c.extractor()
			got := se.DryRunRetrievalRefusal(targets, dest)
			assert.Equal(t, before, names(t, dest), "a dry run writes nothing there")
			assert.NoError(t, se.DryRunRefusal(targets, dest), "nor does a restore that requests no retrieval refuse it")
			se, targets = c.extractor()
			want := se.RestoreRefusal(t.Context(), targets, dest)
			if tc.ifs == "" {
				assert.NoError(t, got)
				assert.NoError(t, want)
				return
			}
			require.Error(t, want)
			var cond *ConditionalRefusal
			if definite {
				assert.False(t, errors.As(got, &cond), "the kernel's own check: %v", got)
				assert.EqualError(t, got, want.Error(), "as RestoreRefusal refuses it")
				return
			}
			require.ErrorAs(t, got, &cond, "a check that can be stricter than the restore's")
			assert.Equal(t, tc.ifs, cond.If)
			assert.EqualError(t, cond.Err, want.Error(), "as RestoreRefusal refuses it")
			assert.Nil(t, cond.Otherwise)
		})
	}
}
