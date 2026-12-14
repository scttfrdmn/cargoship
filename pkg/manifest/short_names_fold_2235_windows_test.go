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
// Windows opens as the short name of SongFileName.txt, wasn't refused. The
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

// TestAliasedAtWrite_FoldsAsNTFS: the check just before a write
// (aliasedAtWrite) took the name Windows found for an alias-form name for
// the name itself when strings.EqualFold matched them, which folds ſ with s
// and the Kelvin sign with k. NTFS keeps each apart (#2192), so a file such
// as ſongfi~1.txt, which a volume that maps ſ to S gives the short name
// SONGFI~1.TXT, was found for that name and taken for the file of it: a
// restore of SONGFI~1.TXT replaced it through its alias. They are compared
// upcased as NTFS upcases them (upcase). A volume that gives such a file
// another short name has nothing to check here.
func TestAliasedAtWrite_FoldsAsNTFS(t *testing.T) {
	for _, tc := range []struct{ name, letter, ascii string }{
		{"long s", "\u017f", "S"},      // ſ, which strings.EqualFold folds with s
		{"Kelvin sign", "\u212a", "K"}, // the Kelvin sign, which strings.EqualFold folds with k
	} {
		t.Run(tc.name, func(t *testing.T) {
			dest := t.TempDir()
			root, err := os.OpenRoot(dest)
			require.NoError(t, err)
			defer func() { _ = root.Close() }()
			other := tc.letter + "ongfi~1.txt"
			alias := tc.ascii + "ONGFI~1.TXT"
			require.True(t, strings.EqualFold(other, alias), "the pair strings.EqualFold takes for one name")
			require.NoError(t, root.WriteFile(other, []byte("the file there"), 0o600))
			got := shortNameOf(t, filepath.Join(dest, other))
			t.Logf("%s's short name: %q", other, got)
			if !strings.EqualFold(got, alias) {
				t.Skipf("the volume gives %s the short name %q, not %s", other, got, alias)
			}

			err = aliasedAtWrite(root, alias)
			require.Error(t, err, "%s opens %s, another name on NTFS, through its alias", alias, other)
			t.Log(err)
			assert.Contains(t, err.Error(), `Windows opens that name as the 8.3 short name of "`+other+`"`)
		})
	}
}
