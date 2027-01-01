package manifest

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRestore_AFailedProbeDropsNoFile_3185 pins round 2 of #3185. When the
// case probe of a destination fails, the restore assumes the platform's
// answer (on macOS and Windows, that it ignores case). That answer was kept,
// as one the probe gave, so the pre-flight and BatchRestore both took it
// as fact. Under --newest-name-wins the older name of a case-only rename
// (Readme.md, then README.md) was left out on that guess: the pre-flight
// didn't judge it, and BatchRestore, which didn't ask again, counted it
// superseded and exited 0.
//
// An answer a probe didn't give isn't kept now. The pre-flight judges the
// older name by every answer, as a dry run does, so it refuses one the
// manifest records no object for, and keeps one that is there. The chunks
// retrieved (RetrievedTargets) hold the older name's. BatchRestore asks
// again. When its probe answers, it selects by that answer. When its probe
// fails too, it refuses the restore as one the probe failed for
// (ErrProbeFailed, beside ErrOutputCollision), so a check of a job leaves
// the job pending. Nothing is written, and no file is dropped on the guess.
func TestRestore_AFailedProbeDropsNoFile_3185(t *testing.T) {
	const older, newer = "/src/Readme.md", "/src/README.md"
	const k1 = "uploads/v1/shard-0/chunk-0.tar.zst" // the older name's chunk (caseRenameChain)
	targets := []string{older, newer}
	failed := errors.New("case probe: read-only file system")
	keeps := func(*os.Root) (bool, error) { return false, nil }
	// probes is a case probe that fails, assuming the destination ignores
	// case, the first fails times it is asked, and then finds it does, with
	// how many times it was asked.
	probes := func(fails int) (func(*os.Root) (bool, error), *int) {
		asked := 0
		return func(*os.Root) (bool, error) {
			asked++
			if asked <= fails {
				return true, failed
			}
			return true, nil
		}, &asked
	}

	t.Run("the pre-flight judges the older name by every answer", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			policy   ExistingFilePolicy
			unstored bool // the manifest records no object for the older name (#3163)
			there    bool // a file is at the older name's path
		}{
			{name: "one the manifest records no object for is refused", unstored: true},
			{name: "one there is kept under --skip-existing", policy: ExistingSkip, there: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				eff, client := caseRenameChain(t)
				if tc.unstored {
					for i := range eff.Files {
						if eff.Files[i].Path == older {
							eff.Files[i].S3Key = ""
						}
					}
				}
				dest := t.TempDir()
				if tc.there {
					require.NoError(t, os.WriteFile(filepath.Join(dest, "Readme.md"), []byte("cargoship-test 3185"), 0o600))
				}
				probe, asked := probes(1)
				se := NewSelectiveExtractor(eff, client, 0).SetNewestNameWins(true).SetExisting(tc.policy).
					SetDestinationProbes(probe, keeps)
				se.ProbeDestination(targets, dest)
				require.Equal(t, 1, *asked)
				refused := slices.ContainsFunc(se.UnwritableTargets(targets, dest), func(r RefusedTarget) bool {
					return r.Target == older
				})
				assert.Equal(t, tc.unstored, refused, "the older name is refused as the restore refuses it on a "+
					"destination that keeps case")
				assert.Equal(t, tc.there, slices.Contains(se.SkippedTargets(targets, dest), older),
					"the older name is kept as the restore keeps it on a destination that keeps case")
			})
		}
	})

	t.Run("its chunk is retrieved, and the write probes again", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			fails int // how many times the case probe fails
		}{
			{name: "the write's probe answers", fails: 1},
			{name: "the write's probe fails too", fails: 2},
		} {
			t.Run(tc.name, func(t *testing.T) {
				eff, client := caseRenameChain(t)
				dest := t.TempDir()
				probe, asked := probes(tc.fails)
				se := NewSelectiveExtractor(eff, client, 0).SetNewestNameWins(true).SetDestinationProbes(probe, keeps)
				se.ProbeDestination(targets, dest)
				require.Equal(t, 1, *asked)
				assert.Contains(t, se.ChunkKeysForPaths(se.RetrievedTargets(targets, dest)), k1,
					"the older name's chunk is retrieved: whether the write leaves the name out is its probe's to say")

				stats, err := se.BatchRestore(restoreCtx(t), targets, dest)
				assert.Equal(t, 2, *asked, "the write asks the probe that failed again")
				if tc.fails == 1 {
					require.NoError(t, err)
					assert.Equal(t, int64(1), stats.Superseded, "by the answer the write's probe gave: %v", stats.Errors)
					assert.Equal(t, int64(1), stats.Restored, "%v", stats.Errors)
					return
				}
				require.ErrorIs(t, err, ErrOutputCollision)
				assert.ErrorIs(t, err, ErrProbeFailed)
				assert.ErrorIs(t, err, failed, "the probe's error")
				assert.ErrorContains(t, err, "1 file(s) from an older version have a name a newer version's file "+
					"supersedes at this destination only by what the restore assumed of it, and the restore would write "+
					"one of the pair: /src/Readme.md (older) and /src/README.md (newer)")
				assert.ErrorContains(t, err, "make the destination writable, so its probe can answer, and restore again, "+
					"or restore the names of each pair separately")
				assert.ErrorContains(t, err, "the destination couldn't be probed, so the restore assumed it ignores "+
					"case: case probe: read-only file system")
				assert.Empty(t, dirEntries(t, dest), "nothing is written")
			})
		}
	})

	t.Run("a probe that answers decides the write, as before", func(t *testing.T) {
		eff, client := caseRenameChain(t)
		dest := t.TempDir()
		probe, asked := probes(0)
		se := NewSelectiveExtractor(eff, client, 0).SetNewestNameWins(true).SetDestinationProbes(probe, keeps)
		se.ProbeDestination(targets, dest)
		stats, err := se.BatchRestore(restoreCtx(t), targets, dest)
		require.NoError(t, err)
		assert.Equal(t, int64(1), stats.Superseded, "%v", stats.Errors)
		assert.Equal(t, 1, *asked, "the answer the pre-flight's probe gave is kept")
	})
}

// TestRestore_AGuessRefusesOnlyWhereItDecidesAWrite_3185 pins round 3 of
// #3185. Round 2 refused a restore under --newest-name-wins whenever a
// failed probe's assumed answer alone superseded an older name. That
// included --skip-existing into a read-only destination that holds every
// file, where the restore writes neither name of the pair whatever the
// answer: v0.57.0 exited 0 there, writing nothing, and round 2 refused it on
// every retry. A guess refuses the restore now only where the restore would
// write a name of the pair: there, it decides what is written.
func TestRestore_AGuessRefusesOnlyWhereItDecidesAWrite_3185(t *testing.T) {
	const older, newer = "/src/Readme.md", "/src/README.md"
	targets := []string{older, newer}
	failed := errors.New("probe: read-only file system")
	assumes := func(*os.Root) (bool, error) { return true, failed } // the platform's answer, on macOS
	for _, tc := range []struct {
		name     string
		policy   ExistingFilePolicy
		there    []string // the names at the destination
		unstored bool     // the manifest records no object for the older name (#3163)
		refused  bool     // the guess decides a write, so the restore is refused
	}{
		{name: "--skip-existing, both names there", policy: ExistingSkip, there: []string{"Readme.md", "README.md"}},
		{name: "the older name not stored, the newer written", unstored: true, refused: true},
		{name: "both names written", refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eff, client := caseRenameChain(t)
			if tc.unstored {
				for i := range eff.Files {
					if eff.Files[i].Path == older {
						eff.Files[i].S3Key = ""
					}
				}
			}
			dest := t.TempDir()
			for _, name := range tc.there {
				require.NoError(t, os.WriteFile(filepath.Join(dest, name), []byte("cargoship-test 3185 "+name), 0o600))
			}
			before := dirEntries(t, dest)
			if runtime.GOOS != "windows" && os.Geteuid() != 0 {
				// Read-only, as a destination whose probes fail is: a write
				// there would fail the restore.
				require.NoError(t, os.Chmod(dest, 0o555))
				t.Cleanup(func() { _ = os.Chmod(dest, 0o755) })
			}
			se := NewSelectiveExtractor(eff, client, 0).SetNewestNameWins(true).SetExisting(tc.policy).
				SetDestinationProbes(assumes, assumes)

			refusal := se.RestoreRefusal(restoreCtx(t), targets, dest)
			stats, err := se.BatchRestore(restoreCtx(t), targets, dest)
			assert.Equal(t, before, dirEntries(t, dest), "nothing is written")
			if tc.refused {
				require.ErrorIs(t, refusal, ErrProbeFailed, "the pre-flight's refusal")
				require.ErrorIs(t, err, ErrProbeFailed)
				assert.ErrorIs(t, err, ErrOutputCollision)
				assert.ErrorContains(t, err, "the restore would write one of the pair: /src/Readme.md (older) and "+
					"/src/README.md (newer)")
				return
			}
			require.NoError(t, refusal)
			require.NoError(t, err, "the guess decides nothing that is written")
			assert.Zero(t, stats.Failed, "%v", stats.Errors)
			assert.Zero(t, stats.Restored, "%v", stats.Errors)
			assert.Equal(t, int64(1), stats.Skipped, "the newer name is kept: %v", stats.Errors)
			assert.Equal(t, int64(1), stats.Superseded, "and the older left out by the guess, as v0.57.0 did")
		})
	}
}

// TestDestAnswers_KeepOnlyAShortNamesAnswerGiven_3185 pins round 2 of #3185
// for the probe of 8.3 short names, which only a restore on Windows asks:
// an answer it assumed, as it failed, isn't kept for the next restore
// there, which asks again. One it gave is.
func TestDestAnswers_KeepOnlyAShortNamesAnswerGiven_3185(t *testing.T) {
	failed := errors.New("short names probe: access denied")
	a := &destAnswers{}
	asked := 0
	live := func(makes bool, err error) func() (bool, error) {
		return func() (bool, error) { asked++; return makes, err }
	}
	makes, err := a.shortNames(live(true, failed))()
	assert.True(t, makes)
	require.ErrorIs(t, err, failed)
	makes, err = a.shortNames(live(false, nil))()
	assert.False(t, makes, "a restore after a failed probe asks again")
	require.NoError(t, err)
	assert.Equal(t, 2, asked)
	makes, err = a.shortNames(live(true, nil))()
	assert.False(t, makes, "the answer the probe gave is kept")
	require.NoError(t, err)
	assert.Equal(t, 2, asked)
}
