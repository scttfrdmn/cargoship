//go:build windows

package manifest

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// junction makes link a junction to target with mklink /J, which needs no
// privilege, as a symbolic link does.
func junction(t *testing.T, link, target string) {
	t.Helper()
	out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
	require.NoError(t, err, "mklink /J: %s", out)
	fi, err := os.Lstat(link)
	require.NoError(t, err)
	t.Logf("Lstat's mode for the junction %s: %v", link, fi.Mode())
}

// TestResolveSourceRoot_Junction pins #2235 item 3 on Windows, where Lstat
// gives a junction ModeIrregular without ModeDir since Go 1.23.
// ResolveSourceRoot took only ModeSymlink for a link, so a source path that
// is a junction came back as it was, not a link: upload and sync recorded no
// source_link, and the scan, which reads the root by Lstat, found a root that
// isn't a directory. A junction is followed now, as a symbolic link is
// (#1359): the directory it points to is read and recorded as source_path,
// and the junction as source_link. RootLinkTarget names where it points.
func TestResolveSourceRoot_Junction(t *testing.T) {
	dir := canonicalDir(t)
	target := filepath.Join(dir, "run-42")
	require.NoError(t, os.Mkdir(target, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(target, "a.txt"), []byte("cargoship-test\n"), 0o600))
	link := filepath.Join(dir, "latest")
	junction(t, link, target)

	r, err := ResolveSourceRoot(link)
	require.NoError(t, err)
	assert.Equal(t, link, r.Given)
	assert.Equal(t, target, r.Resolved, "a junction is followed to its directory, as a symbolic link is")
	assert.True(t, r.IsLink())
	assert.Equal(t, link, r.Link(), "it is recorded as source_link")
	assert.Equal(t, target, RootLinkTarget(link))

	tree, err := ScanLocalTree(r.Resolved, nil)
	require.NoError(t, err)
	require.Len(t, tree.Files, 1)
	assert.Equal(t, "a.txt", tree.Files[0].Path)

	t.Run("a directory under a junction is read as given", func(t *testing.T) {
		sub := filepath.Join(target, "sub")
		require.NoError(t, os.Mkdir(sub, 0o750))
		under := filepath.Join(link, "sub")
		r, err := ResolveSourceRoot(under)
		require.NoError(t, err)
		assert.Equal(t, under, r.Resolved, "only the root itself is followed, as for a symbolic link")
		assert.False(t, r.IsLink())
	})
	t.Run("a junction that doesn't resolve", func(t *testing.T) {
		missing := filepath.Join(dir, "missing")
		dangling := filepath.Join(dir, "dangling")
		junction(t, dangling, missing)
		_, err := ResolveSourceRoot(dangling)
		var le *SourceLinkError
		require.ErrorAs(t, err, &le)
		t.Log(err)
		assert.Contains(t, err.Error(), "source path "+dangling+" is a junction, mount point or other reparse "+
			"point to "+missing+", which doesn't resolve to a directory")
	})
}
