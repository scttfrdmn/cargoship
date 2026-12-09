//go:build windows

package manifest

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWindowsDeviceName_AsThisWindowsReadsIt pins the device rule against
// the running Windows (#2092 review, L3): a name it reserves always, filepath
// asks this Windows about and refuses too, and one it leaves alone, filepath
// does. One with an extension is this Windows' to judge.
func TestWindowsDeviceName_AsThisWindowsReadsIt(t *testing.T) {
	for _, name := range []string{"CON", "con", "NUL", "COM1", "LPT9", "COM¹", "COM²", "COM³", "LPT¹", "CONIN$",
		"CONOUT$", "CON ", "CON.", "COM0", "COM10", "CONX", "CONTRACT.txt", "falcon", "aux.c", "CON.txt"} {
		always, withExt := windowsDeviceName(name)
		local := filepath.IsLocal(name)
		t.Logf("%q: always %v, with an extension %v, local here %v", name, always, withExt, local)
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
// review, L2).
func TestWindowsDirTrailRule_AsRootNameReadsIt(t *testing.T) {
	dest := t.TempDir()
	for _, name := range []string{"d", "d.", "d..", "d...", "d ", "d  ", "d .", "d. ", "d.x"} {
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
