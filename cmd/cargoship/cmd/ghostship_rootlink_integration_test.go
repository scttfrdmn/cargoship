//go:build integration

package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// linkedRuns makes run-42 and run-43, each holding one file, and a link
// "latest" to run-42, all in one directory with every link in its path
// resolved (macOS's /var is a link), so the link resolves to exactly run-42.
func linkedRuns(t *testing.T) (latest, run42, run43 string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privilege on Windows")
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	run42, run43 = filepath.Join(base, "run-42"), filepath.Join(base, "run-43")
	for dir, body := range map[string]string{run42: "cargoship-test 1359 run-42\n", run43: "cargoship-test 1359 run-43\n"} {
		require.NoError(t, os.Mkdir(dir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, filepath.Base(dir)+".txt"), []byte(body), 0o600))
	}
	latest = filepath.Join(base, "latest")
	require.NoError(t, os.Symlink(run42, latest))
	return latest, run42, run43
}

// retarget points the link at target.
func retarget(t *testing.T, link, target string) {
	t.Helper()
	require.NoError(t, os.Remove(link))
	require.NoError(t, os.Symlink(target, link))
}

// linkConfig is writerID's config at version, watching path, with
// follow_root_symlink when follow is set, and extra top-level keys.
func (f *fleetPull) linkConfig(writerID string, version int, extra, path string, follow bool) string {
	s := fmt.Sprintf("id: box-%s\nwriter_id: %s\nversion: %d\n%ss3_config:\n  bucket: %s\nwatch_paths:\n  - path: %s\n",
		writerID, writerID, version, extra, f.e.bucket, path)
	if follow {
		s += "    follow_root_symlink: true\n"
	}
	return s
}

// rootLinksOf is the pins saved in writerID's baseline, read as the JSON a
// reader of the file sees.
func (f *fleetPull) rootLinksOf(t *testing.T, writerID string) map[string]string {
	t.Helper()
	var b struct {
		RootLinks map[string]string `json:"root_links"`
	}
	require.NoError(t, json.Unmarshal(f.savedBaseline(t, writerID), &b))
	return b.RootLinks
}

// sourcePathsUnder is the source_path of every manifest under prefix.
func sourcePathsUnder(ms []*manifest.Manifest) []string {
	var out []string
	for _, m := range ms {
		out = append(out, m.SourcePath)
	}
	return out
}

// TestGhostshipRun_SymlinkedWatchPathNeedsOptIn pins #1359: a watch path that
// is a symbolic link is refused unless the signed config sets
// follow_root_symlink on it, and the refusal names where the link points and
// the key. #1336 refused it with "nothing to upload", naming neither.
func TestGhostshipRun_SymlinkedWatchPathNeedsOptIn(t *testing.T) {
	f := newFleetPull(t)
	latest, run42, _ := linkedRuns(t)

	f.publish(t, "w1", "w1", f.linkConfig("w1", 1, "", latest, false))
	out, err := f.runOnce(t, "w1")
	require.Error(t, err, out)
	want := "watch path " + latest + " is a symbolic link to " + run42 + ", and ghostship follows a symlinked watch " +
		"path only when its config sets follow_root_symlink: true on it (#1359)"
	assert.Contains(t, err.Error(), want)
	assert.Contains(t, err.Error(), "or watch "+run42+" itself")
	st := f.status(t, "w1")
	require.Len(t, st.Sources, 1)
	assert.Equal(t, latest, st.Sources[0].Path)
	assert.False(t, st.Sources[0].OK)
	assert.Contains(t, st.Sources[0].LastError, want)
	assert.Empty(t, f.e.manifestsUnder(t, "writers/w1"), "nothing may be backed up")

	// Turning the opt-in on for a path already watched widens scope, so it
	// needs allow_scope_expansion like any widening.
	f.publish(t, "w1", "w1", f.linkConfig("w1", 2, "", latest, true))
	out, err = f.runOnce(t, "w1")
	require.Error(t, err, out)
	st = f.status(t, "w1")
	assert.Equal(t, 1, st.ConfigVersion, "the widening config must not be adopted")
	assert.Contains(t, st.ConfigError, "now follows a symbolic link (follow_root_symlink)")
	assert.Empty(t, f.e.manifestsUnder(t, "writers/w1"))

	f.publish(t, "w1", "w1", f.linkConfig("w1", 3, "allow_scope_expansion: true\n", latest, true))
	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, out)
	assert.Equal(t, []string{filepath.ToSlash(run42)}, sourcePathsUnder(f.e.manifestsUnder(t, "writers/w1")))
}

// TestGhostshipRun_FollowRootSymlinkPinsTheTarget pins #1359's pinning rule:
// with follow_root_symlink the first cycle backs up the directory the link
// points to and pins it in the writer's baseline. Once the link points
// elsewhere every cycle is refused, naming both directories, and the baseline
// is left as it is. A config version with allow_scope_expansion lets the
// writer pin the link afresh.
func TestGhostshipRun_FollowRootSymlinkPinsTheTarget(t *testing.T) {
	f := newFleetPull(t)
	latest, run42, run43 := linkedRuns(t)

	f.publish(t, "w1", "w1", f.linkConfig("w1", 1, "", latest, true))
	out, err := f.runOnce(t, "w1")
	require.NoError(t, err, out)
	ms := f.e.manifestsUnder(t, "writers/w1")
	require.Len(t, ms, 1)
	assert.Equal(t, filepath.ToSlash(run42), ms[0].SourcePath, "the directory the link points to is backed up")
	require.Len(t, ms[0].Files, 1)
	assert.Equal(t, "run-42.txt", manifest.RelativeToSource(ms[0].SourcePath, ms[0].Files[0].Path))
	assert.Equal(t, map[string]string{latest: run42}, f.rootLinksOf(t, "w1"), "the first cycle pins the link")
	st := f.status(t, "w1")
	require.Len(t, st.Sources, 1)
	assert.Equal(t, latest, st.Sources[0].Path, "the heartbeat names the watch path as configured")
	assert.True(t, st.Sources[0].OK)

	// Another cycle, the link unchanged: nothing to do, and the baseline stays.
	before := f.savedBaseline(t, "w1")
	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, out)
	assert.Equal(t, string(before), string(f.savedBaseline(t, "w1")))

	// The link moves: refused, naming both, and the baseline is unchanged.
	retarget(t, latest, run43)
	out, err = f.runOnce(t, "w1")
	require.Error(t, err, out)
	want := "watch path " + latest + " is a symbolic link to " + run43 + ", but this writer pinned it to " + run42 +
		" when it first backed it up (#1359), so it refuses to back up " + run43
	assert.Contains(t, err.Error(), want)
	assert.Contains(t, err.Error(), "Point the link back at "+run42+", or publish a config version with allow_scope_expansion: true")
	st = f.status(t, "w1")
	assert.False(t, st.Sources[0].OK)
	assert.Contains(t, st.Sources[0].LastError, want)
	assert.Equal(t, string(before), string(f.savedBaseline(t, "w1")), "a refused cycle leaves the baseline as it was")
	assert.Equal(t, []string{filepath.ToSlash(run42)}, sourcePathsUnder(f.e.manifestsUnder(t, "writers/w1")),
		"run-43 must not be backed up")

	// A new config version without allow_scope_expansion keeps the pin.
	f.publish(t, "w1", "w1", f.linkConfig("w1", 2, "", latest, true))
	out, err = f.runOnce(t, "w1")
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "pinned it to "+run42)
	assert.Equal(t, map[string]string{latest: run42}, f.rootLinksOf(t, "w1"))

	// With allow_scope_expansion the writer pins the link afresh.
	f.publish(t, "w1", "w1", f.linkConfig("w1", 3, "allow_scope_expansion: true\n", latest, true))
	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, out)
	assert.Equal(t, map[string]string{latest: run43}, f.rootLinksOf(t, "w1"))
	assert.ElementsMatch(t, []string{filepath.ToSlash(run42), filepath.ToSlash(run43)},
		sourcePathsUnder(f.e.manifestsUnder(t, "writers/w1")))
}

// TestGhostshipRun_ParentSymlinkNeedsOptInAndIsPinned is #1417's repro: a
// watch path share/docs, where share is a symbolic link, was followed without
// follow_root_symlink and never pinned, so repointing share made the next
// `--config-url --once` run back up the other directory's files, exit 0 and
// report OK. Now it is refused without the key, and with it the first cycle
// pins the directory, so the repointed link is refused.
func TestGhostshipRun_ParentSymlinkNeedsOptInAndIsPinned(t *testing.T) {
	f := newFleetPull(t)
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privilege on Windows")
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	docs1, docs2 := filepath.Join(base, "real1", "docs"), filepath.Join(base, "real2", "docs")
	for dir, name := range map[string]string{docs1: "doc.txt", docs2: "other-secret.txt"} {
		require.NoError(t, os.MkdirAll(dir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("cargoship-test 1417 "+name+"\n"), 0o600))
	}
	share := filepath.Join(base, "share")
	require.NoError(t, os.Symlink(filepath.Join(base, "real1"), share))
	docs := filepath.Join(share, "docs")

	f.publish(t, "w1", "w1", f.linkConfig("w1", 1, "", docs, false))
	out, err := f.runOnce(t, "w1")
	require.Error(t, err, "a parent link without follow_root_symlink must be refused: %s", out)
	assert.Contains(t, err.Error(), "watch path "+docs+" resolves to "+docs1+" through the symbolic link "+share)
	assert.Empty(t, f.e.manifestsUnder(t, "writers/w1"), "nothing may be backed up")
	st := f.status(t, "w1")
	require.Len(t, st.Sources, 1)
	assert.False(t, st.Sources[0].OK)

	f.publish(t, "w1", "w1", f.linkConfig("w1", 2, "allow_scope_expansion: true\n", docs, true))
	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, out)
	assert.Equal(t, map[string]string{docs: docs1}, f.rootLinksOf(t, "w1"), "the first cycle pins the directory")
	assert.Equal(t, []string{filepath.ToSlash(docs1)}, sourcePathsUnder(f.e.manifestsUnder(t, "writers/w1")))

	retarget(t, share, filepath.Join(base, "real2"))
	out, err = f.runOnce(t, "w1")
	require.Error(t, err, "a repointed parent link must be refused: %s", out)
	assert.Contains(t, err.Error(), "watch path "+docs+" resolves to "+docs2+" through the symbolic link "+share+
		", but this writer pinned it to "+docs1)
	st = f.status(t, "w1")
	require.Len(t, st.Sources, 1)
	assert.False(t, st.Sources[0].OK, "the heartbeat must report the refusal")
	assert.Equal(t, []string{filepath.ToSlash(docs1)}, sourcePathsUnder(f.e.manifestsUnder(t, "writers/w1")),
		"real2's files must not be backed up")
}

// TestGhostshipRun_ConfigFileFollowsRootSymlink: a --config file can opt in
// too. It has no baseline, so the pin lasts as long as the process.
func TestGhostshipRun_ConfigFileFollowsRootSymlink(t *testing.T) {
	e := newUploadEmulator(t)
	latest, run42, _ := linkedRuns(t)
	cfg := filepath.Join(t.TempDir(), "box.yaml")
	body := "id: box-file\nwriter_id: wf\nversion: 1\ns3_config:\n  bucket: " + e.bucket + "\nwatch_paths:\n" +
		"  - path: " + latest + "\n    follow_root_symlink: true\n"
	require.NoError(t, os.WriteFile(cfg, []byte(floored(body)), 0o600))

	out, err := runGhostship(t, "run", "--config", cfg, "--once", "--ignore-budget", "--region", testRegion,
		"--manifest-cache-dir", t.TempDir(), "--strict")
	require.NoError(t, err, out)
	assert.False(t, strings.Contains(out, "unknown key"), out)
	assert.Equal(t, []string{filepath.ToSlash(run42)}, sourcePathsUnder(e.manifestsUnder(t, "writers/wf")))
}

// TestGhostshipRun_FollowedWatchPathRecordsSourceLink: a fleet version of a
// followed watch path records it as sync's does (#1359, #1386): source_path is
// the directory the link resolved to, and source_link the watch path as
// configured. A watch path that is a directory records no source_link.
func TestGhostshipRun_FollowedWatchPathRecordsSourceLink(t *testing.T) {
	f := newFleetPull(t)
	latest, run42, _ := linkedRuns(t)
	plain := writeSourceTree(t, map[string]string{"p.txt": "cargoship-test 1359 plain\n"})

	cfg := fmt.Sprintf("id: box-w1\nwriter_id: w1\nversion: 1\ns3_config:\n  bucket: %s\nwatch_paths:\n"+
		"  - path: %s\n    follow_root_symlink: true\n  - path: %s\n", f.e.bucket, latest, plain)
	f.publish(t, "w1", "w1", cfg)
	out, err := f.runOnce(t, "w1")
	require.NoError(t, err, out)

	ms := f.e.manifestsUnder(t, "writers/w1")
	require.Len(t, ms, 2)
	bySource := map[string]*manifest.Manifest{}
	for _, m := range ms {
		bySource[m.SourcePath] = m
	}
	followed := bySource[filepath.ToSlash(run42)]
	require.NotNil(t, followed, "the followed watch path is backed up from its directory: %v", sourcePathsUnder(ms))
	assert.Equal(t, filepath.ToSlash(latest), followed.SourceLink)
	assert.Equal(t, filepath.ToSlash(latest), f.e.rawManifest(t, "writers/w1", followed.UploadID)["source_link"])

	direct := bySource[filepath.ToSlash(plain)]
	require.NotNil(t, direct)
	_, has := f.e.rawManifest(t, "writers/w1", direct.UploadID)["source_link"]
	assert.False(t, has, "a directory watch path records no source_link")

	// The next cycle with the link unchanged diffs against that version: nothing to do.
	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, out)
	assert.Len(t, f.e.manifestsUnder(t, "writers/w1"), 2)
}
