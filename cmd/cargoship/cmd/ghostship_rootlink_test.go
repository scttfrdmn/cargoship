package cmd

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoshipconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/launch"
)

// TestWatchRoot pins #1359's rules for a ghostship watch path that is a
// symbolic link: refused without follow_root_symlink, naming the directory and
// the key; with it, followed and pinned on the first cycle, and refused, naming
// both directories, once the link points anywhere else.
func TestWatchRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privilege on Windows")
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	run42, run43 := filepath.Join(base, "run-42"), filepath.Join(base, "run-43")
	require.NoError(t, os.Mkdir(run42, 0o750))
	require.NoError(t, os.Mkdir(run43, 0o750))
	file := filepath.Join(base, "file.txt")
	require.NoError(t, os.WriteFile(file, []byte("cargoship-test\n"), 0o600))
	link := func(name, target string) string {
		p := filepath.Join(base, name)
		require.NoError(t, os.Symlink(target, p))
		return p
	}
	latest := link("latest", "run-42")
	dangling := link("dangling", "missing")
	toFile := link("to-file", file)

	for _, tc := range []struct {
		name    string
		path    string
		follow  bool
		pinned  string
		hints   rootLinkHints
		wantDir string
		wantPin bool
		wantErr []string
	}{
		{name: "a directory", path: run42, wantDir: run42},
		{name: "a directory, follow set", path: run42, follow: true, wantDir: run42},
		{name: "missing: left to the scan", path: filepath.Join(base, "nope"), wantDir: filepath.Join(base, "nope")},
		{name: "a link without the opt-in", path: latest, hints: pullRootLinkHints, wantErr: []string{
			"watch path " + latest + " is a symbolic link to " + run42 + ", and ghostship follows a symlinked watch path " +
				"only when its config sets follow_root_symlink: true on it (#1359). Set follow_root_symlink: true on this " +
				"watch path in the signed config (it widens scope, so publish that version with allow_scope_expansion: " +
				"true), or watch " + run42 + " itself"}},
		{name: "a link on the command line", path: latest, hints: argRootLinkHints, wantErr: []string{
			"is a symbolic link to " + run42, "Pass " + run42 + " itself, or run ghostship from a config whose watch " +
				"path sets follow_root_symlink: true"}},
		{name: "a dangling link without the opt-in", path: dangling, hints: pullRootLinkHints,
			wantErr: []string{"is a symbolic link to " + filepath.Join(base, "missing"), "follow_root_symlink: true"}},
		{name: "first cycle: followed and pinned", path: latest, follow: true, wantDir: run42, wantPin: true},
		{name: "still where it was pinned", path: latest, follow: true, pinned: run42, wantDir: run42},
		{name: "moved", path: latest, follow: true, pinned: run43, hints: pullRootLinkHints, wantErr: []string{
			"watch path " + latest + " is a symbolic link to " + run42 + ", but this writer pinned it to " + run43 +
				" when it first backed it up (#1359), so it refuses to back up " + run42 + ". Point the link back at " +
				run43 + ", or publish a config version with allow_scope_expansion: true, which lets this writer pin " +
				"the link afresh"}},
		{name: "moved, file mode", path: latest, follow: true, pinned: run43, hints: fileRootLinkHints,
			wantErr: []string{"pinned it to " + run43, "or restart the agent"}},
		{name: "no longer a link", path: run42, follow: true, pinned: run43, hints: pullRootLinkHints, wantErr: []string{
			"watch path " + run42 + " is no longer reached through a symbolic link, but this writer pinned it to " + run43,
			"Point the link back at " + run43}},
		{name: "followed, dangling", path: dangling, follow: true,
			wantErr: []string{"watch path " + dangling + " is a symbolic link to " + filepath.Join(base, "missing") +
				", which doesn't resolve to a directory"}},
		{name: "followed, to a file", path: toFile, follow: true,
			wantErr: []string{"watch path " + toFile + " is a symbolic link to " + file + ", which is not a directory"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, pin, err := watchRoot(tc.path, tc.follow, tc.pinned, tc.hints)
			if len(tc.wantErr) > 0 {
				require.Error(t, err)
				for _, w := range tc.wantErr {
					assert.Contains(t, err.Error(), w)
				}
				assert.False(t, pin)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantDir, dir)
			assert.Equal(t, tc.wantPin, pin)
		})
	}
}

// TestCarryRootLinks: a writer keeps its pins across a config change for the
// watch paths that still follow a link, and drops them all when the new config
// sets allow_scope_expansion, which is how an operator lets it follow a link
// that moved (#1359). The same config again keeps them whatever it sets.
// #2712: the pins it drops are kept as the directories to compare the next
// pin with, until each path is pinned again, for the paths still followed.
func TestCarryRootLinks(t *testing.T) {
	prev := rootLinks{"/data/latest": "/data/run-42", "/data/old": "/data/run-1"}
	cfg := func(expand bool, paths ...launch.WatchPath) *launch.GhostShipConfig {
		return &launch.GhostShipConfig{AllowScopeExpansion: expand, WatchPaths: paths}
	}
	followed := launch.WatchPath{Path: "/data/latest", FollowRootSymlink: true}
	plain := launch.WatchPath{Path: "/data/latest"}
	other := launch.WatchPath{Path: "/data/other", FollowRootSymlink: true}
	waiting := rootLinks{"/data/other": "/data/run-7", "/data/gone": "/data/run-9"}

	for _, tc := range []struct {
		name            string
		prev, prevRepin rootLinks
		changed         bool
		next            *launch.GhostShipConfig
		pins, repin     rootLinks
	}{
		{"a removed watch path loses its pin", prev, nil, true, cfg(false, followed),
			rootLinks{"/data/latest": "/data/run-42"}, rootLinks{}},
		{"a path no longer followed loses its pin", prev, nil, true, cfg(false, plain), rootLinks{}, rootLinks{}},
		{"allow_scope_expansion re-pins, keeping the dropped pin to compare with", prev, nil, true, cfg(true, followed),
			rootLinks{}, rootLinks{"/data/latest": "/data/run-42"}},
		{"allow_scope_expansion drops no pin of a path no longer followed", prev, nil, true, cfg(true, plain),
			rootLinks{}, rootLinks{}},
		{"the same config again keeps its pins", prev, nil, false, cfg(true, followed),
			rootLinks{"/data/latest": "/data/run-42"}, rootLinks{}},
		{"no pins", nil, nil, true, cfg(false, followed), rootLinks{}, rootLinks{}},
		{"a dropped pin waits for the path's next pin, across configs", prev, waiting, true, cfg(false, followed, other),
			rootLinks{"/data/latest": "/data/run-42"}, rootLinks{"/data/other": "/data/run-7"}},
		{"and across another widening config", prev, waiting, true, cfg(true, followed, other),
			rootLinks{}, rootLinks{"/data/latest": "/data/run-42", "/data/other": "/data/run-7"}},
		{"and across the same config again", nil, waiting, false, cfg(true, other),
			rootLinks{}, rootLinks{"/data/other": "/data/run-7"}},
		{"a path no longer followed drops it", nil, waiting, true, cfg(false, launch.WatchPath{Path: "/data/other"}),
			rootLinks{}, rootLinks{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pins, repin := carryRootLinks(tc.prev, tc.prevRepin, tc.changed, tc.next)
			assert.Equal(t, tc.pins, pins)
			assert.Equal(t, tc.repin, repin)
		})
	}
}

// TestCarryRepins: a move of a followed link (#2712) is reported until the
// writer adopts a later config version, which acknowledges it.
func TestCarryRepins(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	prev := map[string]fleet.Repin{"/data/latest": {From: "/data/run-42", To: "/data/run-43", At: at}}
	followed := launch.WatchPath{Path: "/data/latest", FollowRootSymlink: true}
	for _, tc := range []struct {
		name    string
		prev    map[string]fleet.Repin
		changed bool
		next    *launch.GhostShipConfig
		want    map[string]fleet.Repin
	}{
		{"the same config again keeps reporting it", prev, false, &launch.GhostShipConfig{WatchPaths: []launch.WatchPath{followed}}, prev},
		{"a later config version acknowledges it", prev, true, &launch.GhostShipConfig{WatchPaths: []launch.WatchPath{followed}}, nil},
		{"a path no longer followed drops it", prev, false,
			&launch.GhostShipConfig{WatchPaths: []launch.WatchPath{{Path: "/data/latest"}}}, map[string]fleet.Repin{}},
		{"none", nil, false, &launch.GhostShipConfig{WatchPaths: []launch.WatchPath{followed}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, carryRepins(tc.prev, tc.changed, tc.next))
		})
	}
}

// TestTakeRepin: a cycle that backs a path up resolves its dropped pin
// (#2712), recording a move to another directory, and undo puts both back.
func TestTakeRepin(t *testing.T) {
	now := time.Date(2026, 12, 2, 3, 4, 5, 0, time.UTC)
	var none *adoptedConfig
	from, _, ok, undo := none.takeRepin("/data/latest", "/data/run-43", false, now)
	assert.False(t, ok)
	assert.Empty(t, from)
	undo()
	assert.Nil(t, none.repinOf("/data/latest"))

	a := &adoptedConfig{repinFrom: rootLinks{"/data/latest": "/data/run-42"}}
	from, _, ok, undo = a.takeRepin("/data/latest", "/data/run-43", false, now)
	assert.True(t, ok)
	assert.Equal(t, "/data/run-42", from)
	assert.Empty(t, a.repinFrom, "resolved")
	assert.Equal(t, &fleet.Repin{From: "/data/run-42", To: "/data/run-43", At: now}, a.repinOf("/data/latest"))
	undo()
	assert.Equal(t, rootLinks{"/data/latest": "/data/run-42"}, a.repinFrom)
	assert.Nil(t, a.repinOf("/data/latest"))

	_, _, ok, _ = a.takeRepin("/data/latest", "/data/run-42", false, now)
	assert.True(t, ok)
	assert.Empty(t, a.repinFrom, "a re-pin to the same directory resolves it too")
	assert.Nil(t, a.repinOf("/data/latest"), "and is no move")

	_, _, ok, _ = a.takeRepin("/data/latest", "/data/run-43", false, now)
	assert.False(t, ok, "once resolved, the path's next pin is a first pin")
}

// TestBuildRunPlan_FollowRootSymlink: the config's per-path opt-in reaches the
// cycle.
func TestBuildRunPlan_FollowRootSymlink(t *testing.T) {
	cfg := &launch.GhostShipConfig{ID: "box", S3Config: cargoshipconfig.S3Config{Bucket: "b"},
		WatchPaths: []launch.WatchPath{{Path: "/data/latest", FollowRootSymlink: true}, {Path: "/data/a"}}}
	_, sources, _, err := buildRunPlan(cfg, "", runDefaults{shardCount: 10, shardStrategy: "round-robin"})
	require.NoError(t, err)
	require.Len(t, sources, 2)
	assert.True(t, sources[0].followRootSymlink)
	assert.False(t, sources[1].followRootSymlink)
}

// TestGhostshipConfig_FollowRootSymlinkIsAKnownKey: the new key passes #1306's
// unknown-key check, so --strict and sign-config accept it.
func TestGhostshipConfig_FollowRootSymlinkIsAKnownKey(t *testing.T) {
	raw := []byte("id: box-1\nversion: 1\ns3_config:\n  bucket: my-bucket\nwatch_paths:\n" +
		"  - path: /data/latest\n    follow_root_symlink: true\n")
	unknown, err := fleet.UnknownKeys(raw, &launch.GhostShipConfig{})
	require.NoError(t, err)
	assert.Empty(t, unknown)

	cfg := writeTypoBox(t, string(raw))
	out, err := runGhostship(t, "validate-config", cfg, "--strict")
	require.NoError(t, err, out)
	assert.Contains(t, out, "OK: config is valid")
	assert.False(t, strings.Contains(out, "unknown key"), out)
}

// TestGhostshipPipelineParams_SourceLink: a cycle that followed a watch path
// hands the link to the pipeline, which records it as source_link (#1359).
func TestGhostshipPipelineParams_SourceLink(t *testing.T) {
	p := syncRunParams{sourcePath: "/data/run-42", sourceLink: "/data/latest"}
	cfg := newSyncPipelineConfig(ghostshipPipelineParams(p, nil, "full", "", nil, "", 1))
	assert.Equal(t, "/data/run-42", cfg.SourcePath)
	assert.Equal(t, "/data/latest", cfg.SourceLink)

	cfg = newSyncPipelineConfig(ghostshipPipelineParams(syncRunParams{sourcePath: "/data/a"}, nil, "full", "", nil, "", 1))
	assert.Empty(t, cfg.SourceLink, "a watch path that is a directory records no link")
}

// TestWatchRoot_ParentLink pins #1417: a watch path with a symbolic link in a
// parent directory (/x/share/docs, where share is a link) is followed through
// that link as much as a watch path that is a link itself. It is refused
// without follow_root_symlink, and pinned with it, so a repointed parent link
// is refused rather than backed up under the same dataset. watchRoot used to
// check only the last component, so it backed up wherever share pointed.
func TestWatchRoot_ParentLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privilege on Windows")
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	real1, real2 := filepath.Join(base, "real1"), filepath.Join(base, "real2")
	for _, d := range []string{real1, real2} {
		require.NoError(t, os.MkdirAll(filepath.Join(d, "docs"), 0o750))
	}
	share := filepath.Join(base, "share")
	require.NoError(t, os.Symlink(real1, share))
	docs := filepath.Join(share, "docs")
	docs1, docs2 := filepath.Join(real1, "docs"), filepath.Join(real2, "docs")

	_, _, err = watchRoot(docs, false, "", pullRootLinkHints)
	require.Error(t, err, "a parent link must need the opt-in")
	assert.Contains(t, err.Error(), "watch path "+docs+" resolves to "+docs1+" through the symbolic link "+share+
		", and ghostship follows a symlinked watch path only when its config sets follow_root_symlink: true on it")
	assert.Contains(t, err.Error(), "or watch "+docs1+" itself")

	_, _, err = watchRoot(docs, false, "", argRootLinkHints)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Pass "+docs1+" itself")

	dir, pin, err := watchRoot(docs, true, "", pullRootLinkHints)
	require.NoError(t, err)
	assert.Equal(t, docs1, dir, "followed to the directory the path resolves to")
	assert.True(t, pin, "the first cycle pins it")

	dir, pin, err = watchRoot(docs, true, docs1, pullRootLinkHints)
	require.NoError(t, err)
	assert.Equal(t, docs1, dir)
	assert.False(t, pin)

	// share is repointed: refused, naming both directories.
	require.NoError(t, os.Remove(share))
	require.NoError(t, os.Symlink(real2, share))
	_, _, err = watchRoot(docs, true, docs1, pullRootLinkHints)
	require.Error(t, err, "a repointed parent link must be refused")
	assert.Contains(t, err.Error(), "watch path "+docs+" resolves to "+docs2+" through the symbolic link "+share+
		", but this writer pinned it to "+docs1+" when it first backed it up (#1359), so it refuses to back up "+docs2)

	// share becomes a directory: no longer through a link, still pinned.
	require.NoError(t, os.Remove(share))
	require.NoError(t, os.MkdirAll(filepath.Join(share, "docs"), 0o750))
	_, _, err = watchRoot(docs, true, docs1, pullRootLinkHints)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "watch path "+docs+" is no longer reached through a symbolic link, but this writer pinned it to "+docs1)
}

// TestTakeRepin_ARelativePinOfTheSameDirectoryIsNoMove pins #2731's review
// round 2. A pin saved before the #1717 follow-up is relative, and the
// directory a cycle pins is absolute, so a widening config's dropped pin of
// data/run-42 compared unequal with the same directory, pinned again: a
// false WARN, and a move every heartbeat reported until a later config. A
// relative pin names the directory it resolves to from here (resolvedPin).
func TestTakeRepin_ARelativePinOfTheSameDirectoryIsNoMove(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	for _, d := range []string{"run-42", "run-43"} {
		require.NoError(t, os.MkdirAll(filepath.Join(base, "data", d), 0o750))
	}
	t.Chdir(base)
	now := time.Date(2026, 12, 2, 3, 4, 5, 0, time.UTC)

	a := &adoptedConfig{repinFrom: rootLinks{"data/latest": "data/run-42"}}
	from, moved, ok, _ := a.takeRepin("data/latest", filepath.Join(base, "data", "run-42"), false, now)
	assert.True(t, ok)
	assert.Equal(t, "data/run-42", from)
	assert.False(t, moved, "the same directory, pinned again absolute")
	assert.Nil(t, a.repinOf("data/latest"))

	a = &adoptedConfig{repinFrom: rootLinks{"data/latest": "data/run-42"}}
	_, moved, ok, _ = a.takeRepin("data/latest", filepath.Join(base, "data", "run-43"), false, now)
	assert.True(t, ok)
	assert.True(t, moved, "another directory")
	assert.NotNil(t, a.repinOf("data/latest"))
}

// TestWatchRoot_ADirectoryPinnedToItself pins #2731's review round 2: a
// followed link that became a directory once a widening config dropped its
// pin is pinned to itself, so it is backed up as a directory, and a link made
// there later is refused as a move, as a link repointed is.
func TestWatchRoot_ADirectoryPinnedToItself(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privilege on Windows")
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	latest, etc := filepath.Join(base, "latest"), filepath.Join(base, "etc")
	require.NoError(t, os.Mkdir(latest, 0o750))
	require.NoError(t, os.Mkdir(etc, 0o750))

	dir, pin, err := watchRoot(latest, true, latest, pullRootLinkHints)
	require.NoError(t, err, "the directory it is pinned to")
	assert.Equal(t, latest, dir)
	assert.False(t, pin)

	require.NoError(t, os.Remove(latest))
	require.NoError(t, os.Symlink(etc, latest))
	_, _, err = watchRoot(latest, true, latest, pullRootLinkHints)
	require.Error(t, err, "a link made there is a move")
	assert.Contains(t, err.Error(), "#1359")
	assert.Contains(t, err.Error(), etc)
}

// TestCarryPins pins #2731's review round 3: a directory's pin of itself is
// kept apart from the pins of links, in the baseline's dir_pins, which an
// agent before v0.55.0 ignores, and carried as they are: kept by a config
// that doesn't widen the scope, and dropped by one that does, to be
// compared, as a link's pin is, by the next cycle that backs the path up.
func TestCarryPins(t *testing.T) {
	cfg := func(expand bool) *launch.GhostShipConfig {
		return &launch.GhostShipConfig{AllowScopeExpansion: expand, WatchPaths: []launch.WatchPath{
			{Path: "/data/latest", FollowRootSymlink: true}, {Path: "/data/dir", FollowRootSymlink: true},
		}}
	}
	links, dirs := rootLinks{"/data/latest": "/data/run-42"}, rootLinks{"/data/dir": "/data/dir"}

	l, d, r := carryPins(links, dirs, nil, true, cfg(false))
	assert.Equal(t, links, l)
	assert.Equal(t, dirs, d, "kept apart, by a config that doesn't widen")
	assert.Empty(t, r)

	l, d, r = carryPins(links, dirs, nil, true, cfg(true))
	assert.Empty(t, l)
	assert.Empty(t, d)
	assert.Equal(t, rootLinks{"/data/latest": "/data/run-42", "/data/dir": "/data/dir"}, r, "both dropped, to be compared")

	_, d, _ = carryPins(links, dirs, nil, false, cfg(true))
	assert.Equal(t, dirs, d, "the same config again keeps them")
}

// TestSelfPin pins #2758 review: a followed watch path that watchRoot found
// reached through no link is pinned to itself as it is, made absolute, not
// resolved again, and only while it is a directory itself, as Lstat reads it.
// A link or a file there now is refused; a path that is gone is left to the
// scan.
func TestSelfPin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privilege on Windows")
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	dir, file, link := filepath.Join(base, "dir"), filepath.Join(base, "file"), filepath.Join(base, "link")
	require.NoError(t, os.Mkdir(dir, 0o750))
	require.NoError(t, os.WriteFile(file, []byte("cargoship-test 2758\n"), 0o600))
	require.NoError(t, os.Symlink(dir, link))

	got, err := selfPin(dir)
	require.NoError(t, err)
	assert.Equal(t, dir, got)

	got, err = selfPin(filepath.Join(base, "gone"))
	require.NoError(t, err, "a path that is gone is the scan's to name")
	assert.Empty(t, got)

	for path, what := range map[string]string{link: "is a symbolic link now", file: "is not a directory now"} {
		got, err = selfPin(path)
		require.Error(t, err, path)
		assert.Empty(t, got)
		assert.Contains(t, err.Error(), "watch path "+path+", which follow_root_symlink is set on, "+what+
			", where this cycle found a directory reached through no link")
	}
}
