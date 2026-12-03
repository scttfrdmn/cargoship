package manifest

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// canonicalDir is a temp directory with every link in its path resolved
// (macOS's /var is a link), so a link to it resolves to exactly this path.
func canonicalDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	return dir
}

// TestResolveSourceRoot pins #1359: a source path that is a symbolic link to a
// directory resolves to that directory; anything that isn't a link comes back
// as given, for the caller's own checks; a link that doesn't lead to a
// directory is an error naming where it points.
func TestResolveSourceRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privilege on Windows")
	}
	dir := canonicalDir(t)
	target := filepath.Join(dir, "run-42")
	require.NoError(t, os.Mkdir(target, 0o750))
	file := filepath.Join(dir, "file.txt")
	require.NoError(t, os.WriteFile(file, []byte("cargoship-test\n"), 0o600))
	link := filepath.Join(dir, "latest")
	require.NoError(t, os.Symlink(target, link))
	relLink := filepath.Join(dir, "rel")
	require.NoError(t, os.Symlink("run-42", relLink))
	chain := filepath.Join(dir, "chain")
	require.NoError(t, os.Symlink(link, chain))
	dangling := filepath.Join(dir, "dangling")
	require.NoError(t, os.Symlink("missing", dangling))
	toFile := filepath.Join(dir, "to-file")
	require.NoError(t, os.Symlink(file, toFile))

	for _, tc := range []struct {
		name, path, resolved string
	}{
		{"directory", target, target},
		{"link", link, target},
		{"relative link", relLink, target},
		{"link to a link", chain, target},
		{"regular file, left to the caller", file, file},
		{"missing path, left to the caller", filepath.Join(dir, "nope"), filepath.Join(dir, "nope")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := ResolveSourceRoot(tc.path)
			require.NoError(t, err)
			assert.Equal(t, tc.path, r.Given)
			assert.Equal(t, tc.resolved, r.Resolved)
			assert.Equal(t, tc.path != tc.resolved, r.IsLink())
			if r.IsLink() {
				assert.Equal(t, tc.path, r.Link())
			} else {
				assert.Empty(t, r.Link())
			}
		})
	}

	t.Run("dangling link", func(t *testing.T) {
		_, err := ResolveSourceRoot(dangling)
		var le *SourceLinkError
		require.ErrorAs(t, err, &le)
		assert.ErrorIs(t, err, fs.ErrNotExist)
		assert.Contains(t, err.Error(), "source path "+dangling+" is a symbolic link to "+filepath.Join(dir, "missing")+
			", which doesn't resolve to a directory")
	})
	t.Run("link to a file", func(t *testing.T) {
		_, err := ResolveSourceRoot(toFile)
		require.Error(t, err)
		assert.Equal(t, "source path "+toFile+" is a symbolic link to "+file+", which is not a directory", err.Error())
	})
	t.Run("relative path is made absolute", func(t *testing.T) {
		t.Chdir(dir)
		r, err := ResolveSourceRoot("latest")
		require.NoError(t, err)
		assert.Equal(t, link, r.Given)
		assert.Equal(t, target, r.Resolved)
	})
}

// TestScanLocalTree_SymlinkedRootNamesTarget: a caller that scans a symlinked
// root without resolving it is refused, and the refusal names where the root
// points (#1359).
func TestScanLocalTree_SymlinkedRootNamesTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privilege on Windows")
	}
	target := canonicalDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(target, "a.txt"), []byte("cargoship-test\n"), 0o600))
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(target, link))

	tree, err := ScanLocalTree(link, nil)
	require.NoError(t, err)
	require.Len(t, tree.Skipped, 1)
	assert.Equal(t, "symbolic link to "+target+" (not followed)", tree.Skipped[0].Reason())
	err = tree.NothingToUpload(link)
	var nothing *NothingToUploadError
	require.ErrorAs(t, err, &nothing)
	assert.Contains(t, err.Error(), "nothing to upload: 1 symbolic link skipped: the source path "+link+
		" is a symbolic link to "+target+", which is not followed here; pass "+target+" itself")
}

// TestLatestForRoot pins how sync matches versions to a source (#1359): on the
// resolved directory, so a manifest without source_link (every one written
// before it) still matches its directory, and a link continues the dataset of
// the directory it points to now. ViaGiven is the newest version synced under
// the path as given, to tell a retargeted link.
func TestLatestForRoot(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	at := func(h int) time.Time { return t0.Add(time.Duration(h) * time.Hour) }
	dirRun42 := &Manifest{UploadID: "dir-42", SourcePath: "/data/run-42", CreatedAt: at(0)} // a plain sync, no source_link
	via42 := &Manifest{UploadID: "via-42", SourcePath: "/data/run-42", SourceLink: "/data/latest", CreatedAt: at(1)}
	via43 := &Manifest{UploadID: "via-43", SourcePath: "/data/run-43", SourceLink: "/data/latest", CreatedAt: at(2)}
	dirLatest := &Manifest{UploadID: "dir-latest", SourcePath: "/data/latest", CreatedAt: at(3)} // latest was a directory once
	other := &Manifest{UploadID: "other", SourcePath: "/elsewhere", CreatedAt: at(4)}

	for _, tc := range []struct {
		name             string
		manifests        []*Manifest
		root             SourceRoot
		latest, viaGiven *Manifest
		retargeted       bool
	}{
		{"a directory matches its manifests without source_link, as before",
			[]*Manifest{dirRun42, other}, SourceRoot{"/data/run-42", "/data/run-42"}, dirRun42, dirRun42, false},
		{"a link continues the dataset of its directory, synced without the link",
			[]*Manifest{dirRun42, other}, SourceRoot{"/data/latest", "/data/run-42"}, dirRun42, nil, false},
		{"the newest version of the directory, whichever path it was synced through",
			[]*Manifest{dirRun42, via42}, SourceRoot{"/data/run-42", "/data/run-42"}, via42, dirRun42, false},
		{"the link still points where it did",
			[]*Manifest{dirRun42, via42}, SourceRoot{"/data/latest", "/data/run-42"}, via42, via42, false},
		{"the link moved: run-43 has no version yet",
			[]*Manifest{dirRun42, via42}, SourceRoot{"/data/latest", "/data/run-43"}, nil, via42, true},
		{"the link moved back: run-42's dataset, warned",
			[]*Manifest{dirRun42, via42, via43}, SourceRoot{"/data/latest", "/data/run-42"}, via42, via43, true},
		{"the path is a directory now, after being a link",
			[]*Manifest{via43}, SourceRoot{"/data/latest", "/data/latest"}, nil, via43, true},
		{"the path is a link now, after being a directory",
			[]*Manifest{dirLatest, via43}, SourceRoot{"/data/latest", "/data/run-43"}, via43, dirLatest, true},
		{"nothing stored", nil, SourceRoot{"/data/latest", "/data/run-42"}, nil, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := LatestForRoot(tc.manifests, tc.root)
			assert.Same(t, tc.latest, v.Latest)
			assert.Same(t, tc.viaGiven, v.ViaGiven)
			assert.Equal(t, tc.retargeted, v.Retargeted(tc.root))
		})
	}
}

// TestSourceLinkError_Unwrap: the cause stays reachable.
func TestSourceLinkError_Unwrap(t *testing.T) {
	err := &SourceLinkError{Path: "/l", Target: "/t", Err: fs.ErrPermission}
	assert.True(t, errors.Is(err, fs.ErrPermission))
}
