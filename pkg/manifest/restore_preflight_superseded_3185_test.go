package manifest

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPreflight_SelectsTheFilesTheRestoreWrites_3185 pins #3185. Under
// --newest-name-wins, a restore leaves out a file whose name a newer
// version's name supersedes on its destination (#1043): Readme.md, then
// README.md, on one that ignores case. Its pre-flight (UnwritableTargets,
// SkippedTargets), which chooses the chunks a Glacier retrieval requests and
// what a dry run says, never looked at the superseded names, so it refused,
// or kept, the older one: the restore counted it superseded and exited 0.
// The pre-flight now makes the restore's own selection first, by the
// answers the restore's probes of the destination gave (here, those of
// RestoreRefusal's), so it judges only the files the restore writes.
func TestPreflight_SelectsTheFilesTheRestoreWrites_3185(t *testing.T) {
	const older, newer = "/src/Readme.md", "/src/README.md"
	targets := []string{older, newer}
	for _, tc := range []struct {
		name     string
		policy   ExistingFilePolicy
		unstored bool                    // the manifest records no object for the older name (#3163)
		there    func(dest string) error // what is at the older name's path at the destination
		// sensitive is whether the case needs a destination that keeps case
		// itself, so that what is at the older name isn't at the newer's.
		sensitive bool
	}{
		{name: "a file the manifest records no object for", unstored: true},
		{name: "a directory at its path, under --overwrite", policy: ExistingOverwrite, sensitive: true,
			there: func(dest string) error { return os.Mkdir(filepath.Join(dest, "Readme.md"), 0o755) }},
		{name: "a file at its path, under --skip-existing", policy: ExistingSkip,
			there: func(dest string) error {
				return os.WriteFile(filepath.Join(dest, "Readme.md"), []byte("cargoship-test 3185"), 0o600)
			}},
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
			if tc.sensitive && destIgnoresCase(t, dest) {
				t.Skip("the destination filesystem ignores case, so the newer name's path holds it too")
			}
			if tc.there != nil {
				require.NoError(t, tc.there(dest))
			}
			se := NewSelectiveExtractor(eff, client, 0).SetNewestNameWins(true).SetExisting(tc.policy)
			se.caseProbe = func(*os.Root) (bool, error) { return true, nil } // the destination ignores case

			require.NoError(t, se.RestoreRefusal(restoreCtx(t), targets, dest))
			for _, r := range se.UnwritableTargets(targets, dest) {
				assert.NotEqual(t, older, r.Target, "the pre-flight refused a file the restore doesn't write: %v", r.Err)
			}
			assert.NotContains(t, se.SkippedTargets(targets, dest), older,
				"the pre-flight kept a file the restore doesn't write")

			stats, err := se.BatchRestore(restoreCtx(t), targets, dest)
			require.NoError(t, err)
			assert.Equal(t, int64(1), stats.Superseded, "the restore leaves the older name out: %v", stats.Errors)
			assert.Zero(t, stats.Failed, "%v", stats.Errors)
			if len(stats.SupersededPaths) == 1 {
				assert.Contains(t, stats.SupersededPaths[0], older)
			}
		})
	}
}

// TestPreflight_ADryRunDropsNoFileOnAGuess_3185 pins the rule of #3185 for a
// pre-flight that hasn't probed the destination, as a dry run's, which
// writes nothing there (#2112): a name is left out only when every answer
// the probes can give supersedes it. Readme.md and README.md are one file
// only where the destination ignores case, so both are judged, and the
// older is refused, as the restore refuses it on a destination that keeps
// case. Its chunk is never dropped on a guess.
func TestPreflight_ADryRunDropsNoFileOnAGuess_3185(t *testing.T) {
	const older = "/src/Readme.md"
	eff, client := caseRenameChain(t)
	for i := range eff.Files {
		if eff.Files[i].Path == older {
			eff.Files[i].S3Key = ""
		}
	}
	dest := t.TempDir()
	se := NewSelectiveExtractor(eff, client, 0).SetNewestNameWins(true)
	asked := 0
	se.caseProbe = func(*os.Root) (bool, error) { asked++; return true, nil }
	refused := se.UnwritableTargets([]string{older, "/src/README.md"}, dest)
	assert.True(t, slices.ContainsFunc(refused, func(r RefusedTarget) bool { return r.Target == older }),
		"%v", refused)
	assert.Zero(t, asked, "the pre-flight of a dry run asks no probe, which writes at the destination")
	entries, err := os.ReadDir(dest)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

// TestProbeDestination_AnswersOnceAndLeavesNothing_3185 pins the probes a
// restore that isn't a dry run asks before its pre-flight (#3185). They are
// asked once: the pre-flight and BatchRestore select by the same answers,
// so the pre-flight leaves out the older name the restore leaves out. Each
// probe removes what it made, so a pre-flight that refuses a file leaves
// the destination as it was, and a destination that isn't there is neither
// made nor probed.
func TestProbeDestination_AnswersOnceAndLeavesNothing_3185(t *testing.T) {
	const older, newer, gone = "/src/Readme.md", "/src/README.md", "/src/gone.txt"
	targets := []string{older, newer, gone}
	chain := func(t *testing.T) (*Manifest, *mockS3Client) {
		t.Helper()
		eff, client := caseRenameChain(t)
		// A file the manifest records no object for, which the pre-flight
		// refuses (#3163).
		eff.Files = append(eff.Files, FileEntry{Path: gone, Size: 1})
		return eff, client
	}
	listing := func(t *testing.T, dir string) []string {
		t.Helper()
		var names []string
		require.NoError(t, filepath.WalkDir(dir, func(p string, _ os.DirEntry, err error) error {
			names = append(names, p)
			return err
		}))
		return names
	}

	t.Run("the answers are asked once, and the pre-flight selects by them", func(t *testing.T) {
		eff, client := chain(t)
		dest := t.TempDir()
		se := NewSelectiveExtractor(eff, client, 0).SetNewestNameWins(true)
		asked := 0
		se.caseProbe = func(*os.Root) (bool, error) { asked++; return true, nil }
		se.ProbeDestination(targets, dest)
		require.Equal(t, 1, asked)
		var refused []string
		for _, r := range se.UnwritableTargets(targets, dest) {
			refused = append(refused, r.Target)
		}
		assert.Equal(t, []string{gone}, refused, "the older name, which the restore doesn't write, isn't judged")
		stats, err := se.BatchRestore(restoreCtx(t), targets, dest)
		require.NoError(t, err)
		assert.Equal(t, int64(1), stats.Superseded, "%v", stats.Errors)
		assert.Equal(t, int64(1), stats.Restored, "%v", stats.Errors)
		assert.Equal(t, int64(1), stats.Failed, "%v", stats.Errors)
		assert.Equal(t, 1, asked, "BatchRestore decides by the answers the pre-flight did")
	})

	t.Run("a pre-flight refusal leaves the destination as it was", func(t *testing.T) {
		eff, client := chain(t)
		dest := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dest, "kept.txt"), []byte("cargoship-test 3185"), 0o600))
		before := listing(t, dest)
		se := NewSelectiveExtractor(eff, client, 0).SetNewestNameWins(true) // the real probes
		se.ProbeDestination(targets, dest)
		refused := se.UnwritableTargets(targets, dest)
		require.True(t, slices.ContainsFunc(refused, func(r RefusedTarget) bool { return r.Target == gone }),
			"%v", refused)
		assert.Equal(t, before, listing(t, dest), "the probes left nothing there")
	})

	t.Run("a destination that isn't there is neither made nor probed", func(t *testing.T) {
		eff, client := chain(t)
		dest := filepath.Join(t.TempDir(), "not-yet")
		se := NewSelectiveExtractor(eff, client, 0).SetNewestNameWins(true)
		asked := 0
		se.caseProbe = func(*os.Root) (bool, error) { asked++; return true, nil }
		se.ProbeDestination(targets, dest)
		assert.Zero(t, asked)
		assert.NoDirExists(t, dest)
	})
}
