package cmd

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResumeClean_AnUploadIDWhoseStateDoesNotParse pins #2211. `resume clean
// <id>` loaded the state before it removed it, so a state file that doesn't
// parse, truncated by a full disk or a crash, failed with "failed to parse
// state file (may be corrupted)", and --older-than and --completed skip such
// a file. No form of `resume clean` removed it, and every `resume` and
// `resume list` warned of it from then on, naming no way to be rid of it. The
// ID's file is removed now, with a warning that says it couldn't be read.
func TestResumeClean_AnUploadIDWhoseStateDoesNotParse(t *testing.T) {
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	for _, tc := range []struct{ name, body string }{
		{"truncated", `{"upload_id": "20261213-2211`},
		// #3166: with the format floor, as this build saves it, so it is read
		// as far as its ID.
		{"another upload's", `{"format_floor": "v0.58", "upload_id": "20261213-22110000000000ff", "bucket": "b"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "20261213-2211000000000001"
			require.NoError(t, os.WriteFile(filepath.Join(dir, id+resume.StateFileExtension), []byte(tc.body), 0o600))
			t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })
			mine := skippedOf(t, id)
			require.Len(t, mine, 1)
			assert.Contains(t, mine[0].String(), "; `cargoship resume clean "+id+"` removes it",
				"the warning every resume and resume list prints names the way to be rid of it")

			out, err := runResumeClean(t, id)
			require.NoError(t, err, out)
			assert.Contains(t, out, "The local resume state of upload "+id+" can't be read")
			assert.Contains(t, out, "removing it anyway")
			assert.Contains(t, out, "Removed the resume state of upload "+id)
			assert.False(t, resume.StateExists(id), "the file is removed")
			assert.Empty(t, skippedOf(t, id), "and no longer warned of")
		})
	}
}

// skippedOf returns the state files of upload id that resume.ListStates
// skips.
func skippedOf(t *testing.T, id string) []resume.SkippedState {
	t.Helper()
	_, skipped, err := resume.ListStates()
	require.NoError(t, err)
	var mine []resume.SkippedState
	for _, s := range skipped {
		if s.UploadID == id {
			mine = append(mine, s)
		}
	}
	return mine
}
