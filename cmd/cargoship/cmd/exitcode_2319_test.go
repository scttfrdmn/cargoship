package cmd

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestExitCode_APathIsNotAUsageError pins #2319 item 1: ExitCode matched
// cobra's usage wordings anywhere in a message, so a runtime error that
// quoted a path holding "accepts " or "unknown command " exited 2, telling a
// script its command line was wrong. Cobra's own errors are now marked as
// usage errors where they are raised, and a message is matched only from
// its start.
func TestExitCode_APathIsNotAUsageError(t *testing.T) {
	unparseableConfigHome(t, "")
	dir := t.TempDir()
	t.Chdir(dir)
	for _, args := range [][]string{
		{"upload", filepath.Join(dir, "who accepts this"), "s3://b/p", "--quiet"},
		{"upload", "accepts this", "s3://b/p", "--quiet"},
		{"sync", filepath.Join(dir, "unknown command dir", "missing"), "s3://b/p", "--quiet"},
		{"sync", "requires at least one", "s3://b/p", "--quiet"},
	} {
		out, err := runRootAll(t, args...)
		require.Error(t, err, "%v: the source doesn't exist: %s", args, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v ran and failed, a runtime error: %v", args, err)
	}
	for _, msg := range []string{
		"open ./who accepts this: no such file or directory",
		`source "./unknown command dir" is not a directory`,
		"stat /data/required flag(s) here: permission denied",
		"walk ./if any flags in the group [x]: denied",
	} {
		assert.Equal(t, ExitError, ExitCode(errors.New(msg)), "%q is a runtime error", msg)
	}
}

// TestCobraUsageErrors_AreMarkedWhereRaised: an argument count, a missing
// required flag and a flag group are usage errors (ErrUsage) as cobra
// returns them through the root (a flag group, through the root's marking),
// not by their text (#2319), and their messages are cobra's own.
func TestCobraUsageErrors_AreMarkedWhereRaised(t *testing.T) {
	unparseableConfigHome(t, "")
	for _, tc := range []struct {
		name, prefix string
		args         []string
	}{
		{"wrong arg count", "accepts 1 arg(s), received 0", []string{"estimate"}},
		{"too few args", "requires at least 1 arg(s)", []string{"create", "upload"}},
		{"missing required flag", `required flag(s) "name"`, []string{"create", "keys"}},
		{"unknown command", `unknown command "not-a-command" for "cargoship"`, []string{"not-a-command"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := runRootAll(t, tc.args...)
			require.Error(t, err)
			if tc.name != "unknown command" { // cobra raises that one in Find, before any hook
				assert.ErrorIs(t, err, ErrUsage, "%v", err)
			}
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.True(t, strings.HasPrefix(err.Error(), tc.prefix), "cobra's message, unchanged: %q", err)
		})
	}
	// #3026: no command holds a cobra flag group now (markExclusive), so a
	// group's error is marked on a command built here, as the root marks its
	// own.
	t.Run("flag group", func(t *testing.T) {
		c := &cobra.Command{Use: "x", RunE: func(*cobra.Command, []string) error { return nil }}
		c.Flags().String("a", "", "")
		c.Flags().String("b", "", "")
		c.MarkFlagsMutuallyExclusive("a", "b")
		markCobraUsageErrors(c)
		c.SetArgs([]string{"--a", "1", "--b", "2"})
		c.SetOut(io.Discard)
		c.SetErr(io.Discard)
		err := c.Execute()
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrUsage, "%v", err)
		assert.True(t, strings.HasPrefix(err.Error(), "if any flags in the group ["), "cobra's message, unchanged: %q", err)
	})
}

// TestResume_ABadUploadIDIsAUsageError pins #2319 item 2: `resume
// ../../victim` printed "Resuming upload: ../../victim", then failed to load
// the state and exited 1, where `resume clean` refuses the same ID with exit
// 2. The ID is now checked first.
func TestResume_ABadUploadIDIsAUsageError(t *testing.T) {
	unparseableConfigHome(t, "")
	for _, id := range []string{"../../victim", "a/b", `a\b`, ".."} {
		out, err := runRootAll(t, "resume", id)
		require.Error(t, err, id)
		assert.Equal(t, ExitUsage, ExitCode(err), "%s: %v", id, err)
		assert.ErrorIs(t, err, resume.ErrInvalidUploadID)
		assert.NotContains(t, out, "Resuming upload", "%s: refused before it says anything", id)
	}
}

// TestDatasetDiff_ABadSelectorIsAUsageErrorBeforeTheListing pins #2319 item
// 3: a selector that can't name a version (a date that isn't one, a
// number below 1, an ID with a path in it) listed every manifest under the
// prefix, then exited 1. It is now refused first, exit 2: the endpoint here
// is dead, so a command that listed fails differently.
func TestDatasetDiff_ABadSelectorIsAUsageErrorBeforeTheListing(t *testing.T) {
	unparseableConfigHome(t, "")
	for _, tc := range []struct{ flag, sel string }{
		{"--from", "2026-13-45"},
		{"--from", "2026-02-30"},
		{"--from", "-1"},
		{"--from", "v-2"},
		{"--from", "0"}, // #2319 review: taken for HEAD, as -1 was
		{"--from", "v0"},
		{"--to", "-0"},
		{"--from", "uploads/20261201-a1b2"},
		{"--to", "2026-13-45"},
	} {
		args := []string{"dataset", "diff", "s3://b/p", "--dataset-id", "d1", "--from", "1", "--to", "2"}
		for i := range args {
			if args[i] == tc.flag {
				args[i+1] = tc.sel
			}
		}
		_, err := runRootAll(t, args...)
		require.Error(t, err, "%s %s", tc.flag, tc.sel)
		assert.Equal(t, ExitUsage, ExitCode(err), "%s %s: %v", tc.flag, tc.sel, err)
		assert.Contains(t, err.Error(), tc.flag)
		assert.Contains(t, err.Error(), tc.sel)
	}
}

// TestResolveSelector_NamingNothingIsAUsageError: a selector that is no
// version number, date or upload ID in the listing (#2319 item 3's `abc`)
// is a usage error, exit 2; it exited 1.
func TestResolveSelector_NamingNothingIsAUsageError(t *testing.T) {
	_, err := resolveSelector(t.Context(), versionFixtures(), nil, "ds", "abc", time.UTC)
	require.Error(t, err)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
}

// TestResumeClean_AFailedDeleteExitsOne pins #2319 item 4: a resume clean
// that couldn't remove a state warned, then reported success, exit 0. It now
// says how many it removed, and exits 1.
func TestResumeClean_AFailedDeleteExitsOne(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("a read-only directory stops a remove only for a non-root user on unix")
	}
	for _, args := range [][]string{
		{"resume", "clean", "--completed"},
		{"resume", "clean", "--older-than", "1h"},
	} {
		t.Run(strings.Join(args[2:], " "), func(t *testing.T) {
			unparseableConfigHome(t, "")
			st := &resume.UploadState{
				UploadID: "20261214-0123456789abcdef", Bucket: "b", Prefix: "p", Region: "us-east-1",
				StartTime: time.Now().Add(-48 * time.Hour), Completed: true, TotalFiles: 1, CompletedFiles: 1, TotalBytes: 1, CompletedBytes: 1,
				Settings: &resume.UploadSettings{},
			}
			require.NoError(t, resume.SaveState(st))
			dir, err := resume.GetStateDir()
			require.NoError(t, err)
			require.NoError(t, os.Chmod(dir, 0o500))
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

			out, err := runRootAll(t, args...)
			require.Error(t, err, "a state it couldn't remove fails the clean: %s", out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.Contains(t, out, st.UploadID, "the warning names the state")
			assert.NotContains(t, out, "✅", "it doesn't report success")
			assert.True(t, resume.StateExists(st.UploadID))
		})
	}
}
