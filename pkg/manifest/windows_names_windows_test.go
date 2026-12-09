//go:build windows

package manifest

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWindowsDeviceName_AsThisWindowsReadsIt pins the device rule against
// the running Windows (#2092 review, L3): a name it reserves always, filepath
// asks this Windows about and refuses too, and one it leaves alone, filepath
// does. One with an extension is this Windows' to judge. "CONIN$ " and
// "CONOUT$." are reserved always, where 11d9276e left them to this Windows:
// filepath asks it (GetFullPathName) of a device name with anything after it
// (#2092 review, nit 2).
func TestWindowsDeviceName_AsThisWindowsReadsIt(t *testing.T) {
	for _, name := range []string{"CON", "con", "NUL", "COM1", "LPT9", "COM¹", "COM²", "COM³", "LPT¹", "CONIN$",
		"CONOUT$", "CONIN$ ", "CONOUT$.", "CON ", "CON.", "COM0", "COM10", "CONX", "CONTRACT.txt", "falcon", "aux.c",
		"CON.txt"} {
		always, withExt := windowsDeviceName(name)
		local := filepath.IsLocal(name)
		full, err := syscall.FullPath(name)
		t.Logf("%q: always %v, with an extension %v, local here %v, full path %q (%v)", name, always, withExt, local,
			full, err)
		switch {
		case always:
			assert.False(t, local, "%q is reserved on every Windows", name)
		case !withExt:
			assert.True(t, local, "%q isn't reserved", name)
		}
	}
}

// TestWindowsDirTrailRule_AsRootNameReadsIt pins the directory rule against
// how this Windows names a directory it makes, and one it opens a file under
// (rootName), so the names its clause gives are the ones Windows uses (#2092
// review, L2), mixed trails of dots and spaces too (#2092 review, nit 1). A
// name of only dots and spaces it makes as no name at all.
func TestWindowsDirTrailRule_AsRootNameReadsIt(t *testing.T) {
	dest := t.TempDir()
	for _, name := range []string{"d", "d.", "d..", "d...", "d ", "d  ", "d .", "d. ", "d.x", "d. .", "d ..", "d.. ",
		". ."} {
		if strings.Trim(name, ". ") == "" {
			const prefix = `\\?\?\`
			full, err := syscall.FullPath(prefix + name)
			require.NoError(t, err)
			t.Logf("%q: made %q", name, full)
			assert.Contains(t, []string{prefix, strings.TrimSuffix(prefix, `\`)}, full,
				"%q: Windows makes it as no name", name)
			assert.Equal(t, "is only dots and spaces, which Windows drops when it makes a directory",
				windowsDirTrailRule(name))
			continue
		}
		made := filepath.Base(rootName(dest, filepath.Join(dest, name)))
		rel, err := filepath.Rel(dest, rootName(dest, filepath.Join(dest, name, "f.txt")))
		require.NoError(t, err)
		opened, _, _ := strings.Cut(rel, `\`)
		rule := windowsDirTrailRule(name)
		t.Logf("%q: made %q, opened %q, rule %q", name, made, opened, rule)
		assert.Equal(t, made != opened, rule != "", "%q: made %q, opened %q", name, made, opened)
		if rule != "" {
			assert.Contains(t, rule, `makes it as "`+made+`", but looks for a file under it in "`+opened+`"`)
		}
	}
}
