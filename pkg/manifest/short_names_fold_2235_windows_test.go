//go:build windows

package manifest

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// shortNameOf is the 8.3 short name Windows gives the file at path, or ""
// when it gives none or can't be asked.
func shortNameOf(t *testing.T, path string) string {
	t.Helper()
	long, err := syscall.UTF16PtrFromString(path)
	require.NoError(t, err)
	buf := make([]uint16, syscall.MAX_PATH)
	n, err := syscall.GetShortPathName(long, &buf[0], uint32(len(buf)))
	if err != nil || n == 0 || int(n) > len(buf) {
		return ""
	}
	return filepath.Base(syscall.UTF16ToString(buf[:n]))
}

// TestAliasedTarget_FoldsAsNTFS pins #2235's follow-up to item 2. Step 3
// (dirNames, aliasedTarget) looked an alias-form name up among its
// directory's names upper-cased by strings.ToUpper, which maps ſ to S and ı
// to I. NTFS keeps each apart from its ASCII letter (#2192's measured
// table), so a name such as ſongfi~1.txt in the directory was taken for the
// file of the name SONGFI~1.TXT, and the restore's write of that name, which
// Windows opens as the short name of SongFileName.txt, wasn't refused here:
// it went to the existing-file policy, and only the check just before the
// write (aliasedAtWrite) kept --overwrite from replacing that file. The
// names are upcased as NTFS upcases them (upcase).
func TestAliasedTarget_FoldsAsNTFS(t *testing.T) {
	for _, tc := range []struct{ name, letter string }{
		{"long s", "\u017f"},    // ſ, which strings.ToUpper makes S
		{"dotless i", "\u0131"}, // ı, which strings.ToUpper makes I
	} {
		t.Run(tc.name, func(t *testing.T) {
			dest := t.TempDir()
			root, err := os.OpenRoot(dest)
			require.NoError(t, err)
			defer func() { _ = root.Close() }()
			ascii := strings.ToUpper(tc.letter)
			long := ascii + "ongFileName.txt"
			alias := ascii + "ONGFI~1.TXT"
			require.NoError(t, root.WriteFile(long, []byte("the file there"), 0o600))
			if got := shortNameOf(t, filepath.Join(dest, long)); !strings.EqualFold(got, alias) {
				t.Skipf("the volume gives %s the short name %q, not %s", long, got, alias)
			}
			other := tc.letter + "ongfi~1.txt"
			require.NoError(t, root.WriteFile(other, []byte("another file"), 0o600))
			longInfo, err := root.Lstat(long)
			require.NoError(t, err)
			at, err := root.Lstat(alias)
			require.NoError(t, err)
			require.True(t, os.SameFile(longInfo, at), "%s opens %s, not %s, as NTFS keeps %s and %s apart",
				alias, long, other, tc.letter, ascii)
			t.Logf("%s's short name: %q", other, shortNameOf(t, filepath.Join(dest, other)))

			err = newDirNames(root).aliasedTarget(alias)
			require.Error(t, err, "%s opens %s through its alias; %s is another file", alias, long, other)
			t.Log(err)
			assert.Contains(t, err.Error(), `Windows opens that name as the 8.3 short name of "`+long+`"`)
		})
	}
}
