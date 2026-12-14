package manifest

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// modeInfo is an fs.FileInfo that has only type bits, as a test's lstat
// gives for a mode it can't make on this OS.
type modeInfo struct {
	name string
	mode fs.FileMode
}

func (m modeInfo) Name() string       { return m.name }
func (m modeInfo) Size() int64        { return 0 }
func (m modeInfo) Mode() fs.FileMode  { return m.mode }
func (m modeInfo) ModTime() time.Time { return time.Time{} }
func (m modeInfo) IsDir() bool        { return m.mode.IsDir() }
func (m modeInfo) Sys() any           { return nil }

// fakeRootLinks reads links on the real file system, but for the paths in
// modes, which lstat gives those type bits, and in targets, which readlink
// gives those targets.
func fakeRootLinks(modes map[string]fs.FileMode, targets map[string]string) rootLinks {
	return rootLinks{
		lstat: func(p string) (fs.FileInfo, error) {
			if m, ok := modes[p]; ok {
				return modeInfo{name: filepath.Base(p), mode: m}, nil
			}
			return os.Lstat(p)
		},
		readlink: func(p string) (string, error) {
			if t, ok := targets[p]; ok {
				return t, nil
			}
			return os.Readlink(p)
		},
	}
}

// TestIsRootLink pins which of the modes Go's Lstat gives a source path is a
// link it is followed through (#2235 item 3): a symbolic link, and on
// Windows since Go 1.23 a junction or a volume mount point, ModeIrregular
// without ModeDir. A OneDrive folder, ModeDir with ModeIrregular, is a
// directory, as for ghostship's watch path (#2205).
func TestIsRootLink(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode fs.FileMode
		link bool
	}{
		{"a symbolic link", fs.ModeSymlink, true},
		{"a junction or a mount point", fs.ModeIrregular, true},
		{"a OneDrive folder", fs.ModeDir | fs.ModeIrregular, false},
		{"a directory", fs.ModeDir, false},
		{"a regular file", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.link, isRootLink(tc.mode))
		})
	}
}

// TestResolveSourceRoot_FollowsAJunction pins #2235 item 3 on every OS, with
// a junction as Windows' Lstat gives it (ModeIrregular): it is followed to
// its directory, as a symbolic link is, and recorded as source_link.
// filepath.EvalSymlinks doesn't follow one, so the root is resolved through
// it as ghostship resolves a watch path (#2205). One that doesn't resolve,
// or resolves to a file, is refused, naming the kind of link.
func TestResolveSourceRoot_FollowsAJunction(t *testing.T) {
	dir := canonicalDir(t)
	target := filepath.Join(dir, "run-42")
	require.NoError(t, os.Mkdir(target, 0o750))
	file := filepath.Join(dir, "file.txt")
	require.NoError(t, os.WriteFile(file, []byte("cargoship-test\n"), 0o600))
	latest, dangling, toFile, rel := filepath.Join(dir, "latest"), filepath.Join(dir, "dangling"),
		filepath.Join(dir, "to-file"), filepath.Join(dir, "rel")
	modes := map[string]fs.FileMode{latest: fs.ModeIrregular, dangling: fs.ModeIrregular,
		toFile: fs.ModeIrregular, rel: fs.ModeIrregular}
	links := fakeRootLinks(modes, map[string]string{latest: target, dangling: filepath.Join(dir, "missing"),
		toFile: file, rel: "run-42"})

	for _, path := range []string{latest, rel} {
		r, err := resolveSourceRoot(path, links)
		require.NoError(t, err, path)
		assert.Equal(t, path, r.Given)
		assert.Equal(t, target, r.Resolved, path)
		assert.True(t, r.IsLink())
		assert.Equal(t, path, r.Link())
	}

	_, err := resolveSourceRoot(dangling, links)
	var le *SourceLinkError
	require.ErrorAs(t, err, &le)
	assert.ErrorIs(t, err, fs.ErrNotExist)
	assert.Contains(t, err.Error(), "source path "+dangling+" is a junction, mount point or other reparse point to "+
		filepath.Join(dir, "missing")+", which doesn't resolve to a directory")

	_, err = resolveSourceRoot(toFile, links)
	require.Error(t, err)
	assert.Equal(t, "source path "+toFile+" is a junction, mount point or other reparse point to "+file+
		", which is not a directory", err.Error())

	t.Run("a OneDrive folder is a directory", func(t *testing.T) {
		od := fakeRootLinks(map[string]fs.FileMode{target: fs.ModeDir | fs.ModeIrregular}, nil)
		r, err := resolveSourceRoot(target, od)
		require.NoError(t, err)
		assert.False(t, r.IsLink())
		assert.Equal(t, target, r.Resolved)
	})
}

// TestFollowRootLinks_AsEvalSymlinks: followRootLinks, which resolves a
// source path through a junction (#2235 item 3), follows symbolic links as
// filepath.EvalSymlinks does: a relative target from the link's directory,
// an absolute one, a chain, and a ".." after a link, from the link's target.
func TestFollowRootLinks_AsEvalSymlinks(t *testing.T) {
	base := canonicalDir(t)
	require.NoError(t, os.MkdirAll(filepath.Join(base, "a", "b", "docs"), 0o750))
	require.NoError(t, os.MkdirAll(filepath.Join(base, "a", "secret"), 0o750))
	for link, target := range map[string]string{
		"rel":   filepath.Join("a", "b"),
		"abs":   filepath.Join(base, "a", "b"),
		"chain": "rel",
		"up":    filepath.Join("a", "b", "docs"),
	} {
		if err := os.Symlink(target, filepath.Join(base, link)); err != nil {
			t.Skipf("can't make a symbolic link here: %v", err)
		}
	}
	sep := string(filepath.Separator)
	for _, path := range []string{
		filepath.Join(base, "rel", "docs"),
		filepath.Join(base, "abs", "docs"),
		filepath.Join(base, "chain", "docs"),
		base + sep + "up" + sep + ".." + sep + ".." + sep + "secret", // not cleaned: a/b/docs/../.. is a
		filepath.Join(base, "a", "b", "docs"),
	} {
		want, err := filepath.EvalSymlinks(path)
		require.NoError(t, err, path)
		got, err := followRootLinks(path, osRootLinks)
		require.NoError(t, err, path)
		assert.Equal(t, want, got, path)
		got, err = resolveLinks(path, osRootLinks)
		require.NoError(t, err, path)
		assert.Equal(t, want, got, path)
	}
}
