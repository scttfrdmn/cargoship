package cmd

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// modeInfo is an fs.FileInfo that has only type bits, as a test's lstat gives
// for a mode it can't make on this OS.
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

// fakeLinks is a linkReader over the real file system, but for the paths in
// modes, which lstat gives those type bits, and in targets, which readlink
// gives those targets.
func fakeLinks(modes map[string]fs.FileMode, targets map[string]string) linkReader {
	return linkReader{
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

// TestFirstLink_ReparsePoints pins #2205 on every OS, with the modes Go's
// Lstat gives on Windows since Go 1.23: a junction or a mount point is
// ModeIrregular without ModeDir. linkInPath took only ModeSymlink for a link,
// so a junction above the watch path, or at it, was no link, and the path was
// backed up without follow_root_symlink and never pinned (#1417's escape). It
// is a link now, as dvc status reads one (linkOnPath, #1829). A OneDrive
// folder, ModeDir with ModeIrregular, is a directory the scan reads through,
// so it isn't. A volume mount point has a junction's reparse tag, so Lstat
// can't tell them apart, and a junction any user makes can name a volume too:
// both are links.
func TestFirstLink_ReparsePoints(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	share := filepath.Join(base, "share")
	docs := filepath.Join(share, "docs")
	for _, tc := range []struct {
		name     string
		at       string // the component with mode
		mode     fs.FileMode
		wantLink string
		wantRest string
	}{
		{"a junction or mount point above it", share, fs.ModeIrregular, share, "docs"},
		{"a symbolic link above it", share, fs.ModeSymlink, share, "docs"},
		{"a junction at it", docs, fs.ModeIrregular, docs, ""},
		{"a OneDrive folder above it", share, fs.ModeDir | fs.ModeIrregular, "", ""},
		{"a directory", share, fs.ModeDir, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			modes := map[string]fs.FileMode{share: fs.ModeDir, docs: fs.ModeDir}
			modes[tc.at] = tc.mode
			got := firstLink(docs, fakeLinks(modes, nil).lstat)
			assert.Equal(t, tc.wantLink, got.path)
			assert.Equal(t, tc.wantRest, got.rest)
			if tc.wantLink != "" {
				assert.Equal(t, tc.mode, got.mode)
			}
		})
	}
}

// TestResolveRoot_FollowsAJunction pins how a followed watch path through a
// junction is resolved (#2205). filepath.EvalSymlinks follows a symbolic link
// only: at a junction in a parent it fails with "not a directory", and it
// leaves one at the end of the path as it is, which watchRoot would have
// pinned as the junction itself. Each link is replaced by its target in turn.
func TestResolveRoot_FollowsAJunction(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	docs1 := filepath.Join(base, "real1", "docs")
	require.NoError(t, os.MkdirAll(docs1, 0o750))
	share, latest := filepath.Join(base, "share"), filepath.Join(base, "latest")
	links := fakeLinks(map[string]fs.FileMode{share: fs.ModeIrregular, latest: fs.ModeIrregular},
		map[string]string{share: filepath.Join(base, "real1"), latest: docs1})

	for _, path := range []string{filepath.Join(share, "docs"), latest} {
		got, err := resolveRoot(path, links)
		require.NoError(t, err, path)
		assert.Equal(t, docs1, got, path)
	}

	_, err = resolveRoot(filepath.Join(base, "nope", "docs"), links)
	require.Error(t, err, "a path that doesn't resolve")
}

// TestFollowLinks_AsEvalSymlinks: followLinks, which resolves a path with a
// junction on it (#2205), follows symbolic links as filepath.EvalSymlinks
// does: a relative target from the link's directory, an absolute one, a
// chain, and a ".." after a link, from the link's target.
func TestFollowLinks_AsEvalSymlinks(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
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
		got, err := followLinks(path, osLinks)
		require.NoError(t, err, path)
		assert.Equal(t, want, got, path)
	}
}
