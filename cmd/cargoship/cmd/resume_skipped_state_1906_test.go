package cmd

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// stateDirWithACorruptState gives the test its own state directory, holding
// a good state and one whose file can't be parsed, as a crash mid-write or a
// disk error leaves one. It returns the bad one's upload ID.
func stateDirWithACorruptState(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	return writeACorruptState(t)
}

// writeACorruptState is stateDirWithACorruptState in the state directory of
// the HOME the test already set.
func writeACorruptState(t *testing.T) string {
	t.Helper()
	require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: "skipped-1906-good", StartTime: time.Now(),
		TotalFiles: 2, CompletedFiles: 1, Settings: &resume.UploadSettings{}}))
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	const bad = "skipped-1906-bad"
	require.NoError(t, os.WriteFile(filepath.Join(dir, bad+resume.StateFileExtension), []byte("{not json"), 0o600))
	return bad
}

// TestResumeCommands_ACorruptStateWarnsOnceOnTheCommandsStderr pins #1906:
// resume.ListStates printed a raw "Warning: failed to load state …" line on
// the process's stderr for a state file it couldn't load, on every call:
// outside the command's writer, an agent's log, and the dashboard's screen.
// The command says it once, on its own stderr.
func TestResumeCommands_ACorruptStateWarnsOnceOnTheCommandsStderr(t *testing.T) {
	for _, args := range [][]string{{"list"}, {"clean"}, {"clean", "--completed"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			bad := stateDirWithACorruptState(t)
			var errOut bytes.Buffer
			var err error
			raw := captureStderr(t, func() {
				_ = captureStdout(t, func() {
					c := NewResumeCmd()
					c.SetArgs(args)
					c.SetOut(io.Discard)
					c.SetErr(&errOut)
					err = c.Execute()
				})
			})
			require.NoError(t, err)
			assert.Equal(t, 1, strings.Count(errOut.String(), "upload "+bad+" can't be read, so it is skipped"),
				"once, on the command's stderr:\n%s", errOut.String())
			// #1936 review round 3, N2: in the same words for each command.
			// `resume clean`'s had no "⚠️  ".
			assert.Contains(t, errOut.String(), "⚠️  Warning: the local resume state of upload "+bad+" can't be read")
			assert.NotContains(t, raw, bad, "nothing raw on the process's stderr")
		})
	}
}
