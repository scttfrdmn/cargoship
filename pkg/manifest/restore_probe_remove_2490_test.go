package manifest

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRemoveProbe_NamesOnlyWhatItLeaves pins #2490 on every platform, with
// no ACL (the #2523 review, T1 to T3): removeProbe says nothing of a probe
// file it removes, and names one it can't, with why. The name is escaped,
// as the destination's path is the user's: one that holds an escape
// sequence, a newline or a bidi override can't drive the terminal. A
// closed root removes nothing, as a directory that denies removal doesn't.
func TestRemoveProbe_NamesOnlyWhatItLeaves(t *testing.T) {
	for _, tc := range []struct {
		name   string
		file   string
		create bool // the probe's file is created first
		closed bool // the root is closed before the remove
	}{
		{name: "removed", file: ".cargoship-case-probe-2490", create: true},
		{name: "left", file: ".cargoship-case-probe-2490", create: true, closed: true},
		// Not created: Windows takes no control character in a name.
		{name: "left, its name escaped", file: ".p-h\x1b[31m\n\u202e", closed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			root, err := os.OpenRoot(dir)
			require.NoError(t, err)
			if tc.create {
				f, err := root.Create(tc.file)
				require.NoError(t, err)
				require.NoError(t, f.Close())
			}
			if tc.closed {
				require.NoError(t, root.Close())
			} else {
				defer func() { _ = root.Close() }()
			}

			var warn bytes.Buffer
			removeProbe(root, tc.file, "ignores case", &warn)
			if !tc.closed {
				assert.Empty(t, warn.String(), "nothing is left, so nothing is said")
				assert.NoFileExists(t, filepath.Join(dir, tc.file))
				return
			}
			assert.Equal(t, "⚠️  Couldn't remove "+strconv.Quote(filepath.Join(dir, tc.file))+", created to check whether the "+
				"destination ignores case, so it is left there (file already closed): delete it once the ACL or attributes "+
				"of the directory that holds it allow it\n", warn.String())
			assert.NotContains(t, warn.String(), "\x1b", "no escape sequence reaches the terminal")
		})
	}
}

// TestLeftDir_NamesItsDirectoryEscaped pins leftDir's escaping, on every
// platform (the #2523 review, round 2, N1): the directory RestoreRefusal
// made to check the destination, and couldn't remove, is named on the
// warnings, and its name is the user's, under the destination, so one that
// holds an escape sequence, a newline or a bidi override can't drive the
// terminal.
func TestLeftDir_NamesItsDirectoryEscaped(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "out\x1b[31m\n\u202e")
	var warn bytes.Buffer
	se := &SelectiveExtractor{warn: &warn}
	se.leftDir(&fs.PathError{Op: "remove", Path: dir, Err: errors.New("operation not permitted")})
	assert.Equal(t, "⚠️  Couldn't remove "+strconv.Quote(dir)+", a directory made to check the restore's destination, so "+
		"it is left there (operation not permitted): the restore makes it too; otherwise delete it once the ACL or "+
		"attributes of the directory that holds it allow it\n", warn.String())
	assert.NotContains(t, warn.String(), "\x1b", "no escape sequence reaches the terminal")
	assert.Equal(t, 1, strings.Count(warn.String(), "\n"), "one line")
}
