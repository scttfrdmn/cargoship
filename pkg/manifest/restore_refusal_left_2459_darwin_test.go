package manifest

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// noRemoval2459 is a new directory whose ACL lets a file or directory be
// made in it and none be removed, as #2448's review found on macOS.
func noRemoval2459(t *testing.T) string {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root removes what an ACL denies")
	}
	dir := filepath.Join(t.TempDir(), "kept")
	require.NoError(t, os.Mkdir(dir, 0o700))
	out, err := exec.Command("/bin/chmod", "+a", "everyone deny delete_child", dir).CombinedOutput()
	require.NoError(t, err, "%s", out)
	t.Cleanup(func() { _ = exec.Command("/bin/chmod", "-N", dir).Run() })
	return dir
}

// TestRestoreRefusal_SaysWhatItCouldntRemove pins the #2459 report that
// RestoreRefusal left a directory it made to check, under an ACL that
// lets one be made there and none be removed, and said nothing of it. A
// refusal now says which is left, whether makeDestDirs made it or the
// check of the restore's writes did. A file that check creates and can't
// remove refuses the restore, as the restore renames each file it writes,
// and names where it is left. The volume's probes' files, which it can't
// remove either, are named on its warnings, which the test reads, as the
// #2523 review asked, and doesn't print (#2490).
func TestRestoreRefusal_SaysWhatItCouldntRemove(t *testing.T) {
	flatten := refusalCase{flatten: true, files: []FileEntry{{Path: "/src/a/x.txt", S3Key: "c0", ObjectETag: "e", Mode: new(uint32(0o644))}, {Path: "/src/b/x.txt", S3Key: "c1", ObjectETag: "e", Mode: new(uint32(0o644))}}}
	t.Run("the destination it made", func(t *testing.T) {
		dest := filepath.Join(noRemoval2459(t), "out")
		se, targets := flatten.extractor()
		var warn bytes.Buffer
		se.warn = &warn
		err := se.RestoreRefusal(t.Context(), targets, dest)
		assert.ErrorIs(t, err, ErrOutputCollision, "the refusal")
		assert.ErrorContains(t, err, "; a directory it made to check is left there, as it couldn't be removed: remove "+
			dest+": permission denied")
		assert.DirExists(t, dest)
		assert.Empty(t, warn.String(), "the probes' files in it are removed, and the refusal names it")
	})
	t.Run("a directory the check of its writes made", func(t *testing.T) {
		dest := noRemoval2459(t)
		ro := filepath.Join(dest, "ro")
		require.NoError(t, os.Mkdir(ro, 0o500))
		t.Cleanup(func() { _ = os.Chmod(ro, 0o700) })
		c := refusalCase{files: []FileEntry{{Path: "/src/new/a.txt", S3Key: "c0", ObjectETag: "e", Mode: new(uint32(0o644))}, {Path: "/src/ro/b.txt", S3Key: "c1", ObjectETag: "e", Mode: new(uint32(0o644))}}}
		se, targets := c.extractor()
		var warn bytes.Buffer
		se.warn = &warn
		err := se.RestoreRefusal(t.Context(), targets, dest)
		assert.Equal(t, 2, strings.Count(warn.String(), "Couldn't remove "), "the probes' files: %s", warn.String())
		assert.EqualError(t, err, "write in destination directory "+ro+": permission denied; a directory it made to check "+
			"is left there, as it couldn't be removed: remove "+filepath.Join(dest, "new")+": permission denied")
		assert.Empty(t, names(t, filepath.Join(dest, "new")), "the file it wrote in it is removed")
	})
	t.Run("a file the check of its writes created", func(t *testing.T) {
		dest := noRemoval2459(t)
		c := refusalCase{files: []FileEntry{{Path: "/src/a.txt", S3Key: "c0", ObjectETag: "e", Mode: new(uint32(0o644))}}}
		se, targets := c.extractor()
		var warn bytes.Buffer
		se.warn = &warn
		err := se.RestoreRefusal(t.Context(), targets, dest)
		require.Error(t, err)
		assert.Equal(t, 2, strings.Count(warn.String(), "Couldn't remove "), "the probes' files: %s", warn.String())
		var left []string // past the volume's probes' files, which batchRestore leaves there too, and names (#2490)
		for _, name := range names(t, dest) {
			if strings.HasPrefix(name, restoreTempPrefix) {
				left = append(left, name)
			}
		}
		require.Len(t, left, 1)
		assert.EqualError(t, err, "write in destination directory "+dest+": a file created there can't be removed, and "+
			"the restore renames each file it writes there, which takes the same right: permission denied ("+
			filepath.Join(dest, left[0])+" is left there)")
	})
}
