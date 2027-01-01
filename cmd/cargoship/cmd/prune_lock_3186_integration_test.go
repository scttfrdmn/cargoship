//go:build integration

package cmd

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// holdLock3186 takes the lock of upload id's runs, as a run of it under this
// state directory holds it, until the test releases it or ends, and returns it.
func holdLock3186(t *testing.T, id string) *resume.UploadLock {
	t.Helper()
	l, err := resume.LockUpload(id)
	require.NoError(t, err, "no run of upload %s holds its lock", id)
	t.Cleanup(func() { _ = l.Release() })
	return l
}

// onAnotherMachine3186 runs f with a home directory of its own, as a
// command on another machine has, so it takes its own locks of upload runs
// (#3186), then puts the home directory back. Nothing else may run in the
// process meanwhile, as nothing does while a race step runs its command.
func onAnotherMachine3186(t *testing.T, f func()) {
	t.Helper()
	other := t.TempDir()
	for _, v := range []string{"HOME", "USERPROFILE"} {
		was, had := os.LookupEnv(v)
		_ = os.Setenv(v, other)
		defer func() {
			if had {
				_ = os.Setenv(v, was)
				return
			}
			_ = os.Unsetenv(v)
		}()
	}
	f()
}

// refusedPrune3186 runs dataset prune of dataset ds under prefix, keeping
// the newest version, with args, as a dry run and then a prune, and fails
// unless each is refused, exit 1, with each of want in its refusal, and
// changes nothing under prefix.
func (e *uploadEmulator) refusedPrune3186(t *testing.T, prefix, ds string, args []string, want ...string) {
	t.Helper()
	e.refusedPruneKeeping3186(t, prefix, ds, 1, args, want...)
}

// refusedPruneKeeping3186 is refusedPrune3186 keeping the newest keep
// versions. Nothing changed is every key under prefix, and each version's
// manifest as stored: a compaction or a stamp stores one again at its key.
func (e *uploadEmulator) refusedPruneKeeping3186(t *testing.T, prefix, ds string, keep int, args []string,
	want ...string) {
	t.Helper()
	before := e.keys(t, prefix)
	bodies := map[string][]byte{}
	for _, m := range deletionTestVersions(t, e, prefix) {
		bodies[m.UploadID] = e.manifestBody(t, prefix, m.UploadID)
	}
	for _, dry := range [][]string{{"--dry-run"}, nil} {
		stdout, stderr, err := e.pruneSplit(t, prefix, ds, keep, append(dry, args...)...)
		t.Logf("%v stdout:\n%s\nstderr:\n%s\nerror: %v", dry, stdout, stderr, err)
		require.Error(t, err, "%v: the prune must be refused", dry)
		assert.Equal(t, ExitError, ExitCode(err), "%v: %v", dry, err)
		assert.ErrorContains(t, err, "refusing to prune dataset "+ds+", so nothing was changed", "%v", dry)
		for _, w := range want {
			assert.ErrorContains(t, err, w, "%v", dry)
		}
		assert.NotContains(t, stdout, "Compacted upload", "%v: it compacts nothing", dry)
		assert.NotContains(t, stdout, "✅ Stored upload", "%v: it stores no version again", dry)
		assert.Equal(t, before, e.keys(t, prefix), "%v: a refused prune changes nothing", dry)
		for id, body := range bodies {
			assert.Equal(t, body, e.manifestBody(t, prefix, id), "%v: the manifest of %s is as it was", dry, id)
		}
	}
}

// TestPrune_IsRefusedWhileARunOfAVersionItRewritesHoldsItsLock pins #3186,
// review round 2. Prune stores again the manifest of a version it keeps
// that it compacts (compactVersion) or stamps (stampVersion, #3005), and
// took no lock of that version's runs. A resume of kept version K under this
// state directory, holding K's lock, could write its final manifest, naming the
// pruned version's objects, after the prune compacted K and passed its
// re-checks, and the prune then deleted those objects, so K couldn't be
// restored. It takes the lock of every upload whose manifest it rewrites,
// as of those whose objects it deletes, before the first write, and is
// refused, its dry run too, while a run holds one.
func TestPrune_IsRefusedWhileARunOfAVersionItRewritesHoldsItsLock(t *testing.T) {
	t.Run("a version it compacts", func(t *testing.T) {
		e := newUploadEmulator(t)
		prefix := fmt.Sprintf("prune-lock-compact-3186-%d", time.Now().UnixNano())
		_, v2 := e.datasetOf2662(t, prefix)
		run := holdLock3186(t, v2.UploadID)

		e.refusedPrune3186(t, prefix, v2.DatasetID, nil, "upload "+v2.UploadID+", a version it keeps, which it compacts,",
			fmt.Sprintf("pid %d", os.Getpid()))

		require.NoError(t, run.Release())
		stdout, stderr, err := e.pruneSplit(t, prefix, v2.DatasetID, 1)
		require.NoError(t, err, "once the run released the lock, the prune goes on:\n%s\n%s", stdout, stderr)
		assert.Contains(t, stdout, "Compacted upload "+v2.UploadID)
	})
	t.Run("a version it stores again", func(t *testing.T) {
		e := newUploadEmulator(t)
		prefix := fmt.Sprintf("prune-lock-stamp-3186-%d", time.Now().UnixNano())
		ids, dataset := e.asOfFullChain3005(t, prefix)
		run := holdLock3186(t, ids[3])

		e.refusedPruneKeeping3186(t, prefix, dataset, 2, nil,
			"upload "+ids[3]+", a version it keeps, which it stores again,", fmt.Sprintf("pid %d", os.Getpid()))

		require.NoError(t, run.Release())
		stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 2)
		require.NoError(t, err, "once the run released the lock, the prune goes on:\n%s\n%s", stdout, stderr)
		assert.Contains(t, stdout, "✅ Stored upload "+ids[3]+" again")
	})
}

// TestPrune_IsRefusedWhileARunOfAPrunedVersionHoldsItsLock pins #3186:
// `cargoship dataset prune` deleted the objects of each version it prunes
// under its uploads/<id>/ without the lock of that upload's runs, which
// every other delete there takes (#3137), so it deleted what a run of the
// version under this state directory stores, as a resume that a final manifest landed
// under late. It takes each one's lock now, as delete does, and is refused
// while a run holds one, naming the version and the run's process, before
// it changes anything. Its dry run takes the same locks, and is refused the
// same way.
func TestPrune_IsRefusedWhileARunOfAPrunedVersionHoldsItsLock(t *testing.T) {
	e := newUploadEmulator(t)
	prefix := fmt.Sprintf("prune-lock-3186-%d", time.Now().UnixNano())
	v1, v2 := e.datasetOf2662(t, prefix)
	run := holdLock3186(t, v1.UploadID)

	e.refusedPrune3186(t, prefix, v2.DatasetID, nil, "upload "+v1.UploadID+", a version it prunes,",
		fmt.Sprintf("pid %d", os.Getpid()), "Let that run finish, or stop it, and run the prune's dry run again")

	require.NoError(t, run.Release())
	stdout, stderr, err := e.pruneSplit(t, prefix, v2.DatasetID, 1)
	require.NoError(t, err, "once the run released the lock, the prune goes on:\n%s\n%s", stdout, stderr)
	assert.NotContains(t, e.keys(t, prefix), prefix+"/uploads/"+v1.UploadID+"/manifest.json.gz", "v1 is pruned")
}

// TestPrune_WithNestedUploadsIsRefusedWhileARunOfOneHoldsItsLock pins
// #3186, as #3155 review, round 4, item 3 did for delete: with
// --allow-nested-uploads, prune deletes the objects of an upload stored
// inside a pruned version's root with it, here B's manifest, which v1's
// names (as TestPrune_RefusesOverAnUploadStoredInsideAPrunedVersionsRoot
// plants it), so it takes that upload's lock too, and is refused, naming
// it, while a run of it holds the lock.
func TestPrune_WithNestedUploadsIsRefusedWhileARunOfOneHoldsItsLock(t *testing.T) {
	e := newUploadEmulator(t)
	n := e.nest2935(t, fmt.Sprintf("prune-lock-nested-3186-%d", time.Now().UnixNano()), false)
	e.plantKey2662(t, n.prefix, n.v1, n.bRoot()+manifest.ManifestFileNameGZ)
	run := holdLock3186(t, n.b.UploadID)

	e.refusedPrune3186(t, n.prefix, n.v2.DatasetID, []string{"--" + allowNestedUploadsFlag},
		"upload "+n.b.UploadID+", stored in a root nested in a version it prunes, which it deletes with them,",
		fmt.Sprintf("pid %d", os.Getpid()))

	require.NoError(t, run.Release())
	e.prunedWithFlag2935(t, n.prefix, n.v2.DatasetID, n.bRoot())
}

// TestPrune_DryRunOnAFreshHomeCreatesNothing pins #3186, as #3155 review,
// round 8, did for delete: the dry run takes the locks without making the
// state directory, says no lock file was found and that the prune would
// make it, and exits 0; the prune makes it, takes the locks, and prunes.
func TestPrune_DryRunOnAFreshHomeCreatesNothing(t *testing.T) {
	e := newUploadEmulator(t)
	prefix := fmt.Sprintf("prune-dry-3186-%d", time.Now().UnixNano())
	v1, v2 := e.datasetOf2662(t, prefix)
	home := emptyHome(t)
	state := filepath.Join(home, ".cargoship", "state")

	stdout, stderr, err := e.pruneSplit(t, prefix, v2.DatasetID, 1, "--dry-run")
	require.NoError(t, err, "%s\n%s", stdout, stderr)
	// #3202 review, round 2: of v1, which it prunes, and v2, which it
	// compacts, it tries the lesser ID's lock first, and says so once.
	first := v1.UploadID
	if v2.UploadID < first {
		first = v2.UploadID
	}
	assert.Contains(t, stdout, "No lock file of upload "+first+"'s runs was found under this state directory ("+state+"): it"+
		" doesn't exist. The prune would create it, then create the lock file there and take the lock")
	assert.Equal(t, 1, strings.Count(stdout, "No lock file of upload"), "once:\n%s", stdout)
	_, err = os.Lstat(filepath.Join(home, ".cargoship"))
	assert.True(t, errors.Is(err, fs.ErrNotExist), "a dry run must create nothing:\n%s", stdout)

	stdout, stderr, err = e.pruneSplit(t, prefix, v2.DatasetID, 1)
	require.NoError(t, err, "the prune makes the state directory, and takes the locks there:\n%s\n%s", stdout, stderr)
	assert.DirExists(t, state)
	left, err := filepath.Glob(filepath.Join(state, "*"+resume.LockExtension))
	require.NoError(t, err)
	assert.Empty(t, left, "and releases the locks once it is done")
}

// TestPrune_ADanglingStateDirectoryLinkRefusesTheDryRunToo pins #3186, as
// #3155 review, round 7, finding (c), did for delete: with the state
// directory a symbolic link to nothing, the prune can't take the locks, so
// it is refused, and its dry run is too, and nothing is changed.
func TestPrune_ADanglingStateDirectoryLinkRefusesTheDryRunToo(t *testing.T) {
	e := newUploadEmulator(t)
	prefix := fmt.Sprintf("prune-dangling-3186-%d", time.Now().UnixNano())
	v1, v2 := e.datasetOf2662(t, prefix)
	home := emptyHome(t)
	state := filepath.Join(home, ".cargoship", "state")
	require.NoError(t, os.MkdirAll(filepath.Dir(state), 0o700))
	if err := os.Symlink(filepath.Join(home, "gone"), state); err != nil {
		t.Skipf("can't make a symbolic link here: %v", err)
	}

	// #3202 review, round 2: it takes the locks sorted by upload ID, of v1,
	// which it prunes, and of v2, which it compacts, so the first it can't
	// take is the lesser ID's.
	first := "upload " + v1.UploadID + ", a version it prunes,"
	if v2.UploadID < v1.UploadID {
		first = "upload " + v2.UploadID + ", a version it keeps, which it compacts,"
	}
	e.refusedPrune3186(t, prefix, v2.DatasetID, nil, "the lock of the runs of "+first+" under this state directory ("+
		state+") can't be taken", "isn't a directory")
}
