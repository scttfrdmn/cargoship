package cmd

import (
	"bytes"
	"io"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// runResumeClean runs `cargoship resume clean ARGS...` and returns its output.
func runResumeClean(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	root := &cobra.Command{Use: "cargoship", SilenceUsage: true}
	root.AddCommand(NewResumeCmd())
	root.SetArgs(append([]string{"resume", "clean"}, args...))
	root.SetOut(&out)
	root.SetErr(&out)
	err := root.Execute()
	return out.String(), err
}

// TestResumeClean_AnUploadID pins #1795 review round 2: a resume refused
// before it writes anything keeps the upload's local state, and says to
// remove it with `resume clean UPLOAD_ID` once what it stored is deleted.
// `resume clean` removed only states of an age, every other one that old
// with it. With an ID it removes that upload's state, and the snapshot saved
// beside it, whatever its age, and no other.
func TestResumeClean_AnUploadID(t *testing.T) {
	save := func(t *testing.T, id string) {
		t.Helper()
		require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, Bucket: "b", Prefix: "p",
			StartTime: time.Now(), Settings: &resume.UploadSettings{}}))
		t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })
	}
	const id, other = "20261206-1795c1ea0000000a", "20261206-1795c1ea0000000b"

	t.Run("removes that state and its snapshot, and no other", func(t *testing.T) {
		save(t, id)
		save(t, other)
		require.NoError(t, resume.SaveParentSnapshot(id, &resume.ParentSnapshot{UploadID: "20261206-parent"}))

		out, err := runResumeClean(t, id)
		require.NoError(t, err, out)
		assert.Contains(t, out, "Removed the resume state of upload "+id)
		assert.False(t, resume.StateExists(id), "a state a day younger than the default age is removed")
		snap, serr := resume.LoadParentSnapshot(id)
		require.NoError(t, serr)
		assert.Nil(t, snap, "and the snapshot saved beside it")
		assert.True(t, resume.StateExists(other), "no other state is removed")
	})

	for _, tc := range []struct {
		name string
		args []string
		code int
	}{
		{"an upload with no state", []string{"20261206-1795c1ea0000000c"}, ExitError},
		{"an ID that can't name a state", []string{"../escape"}, ExitUsage},
		{"with --completed", []string{id, "--completed"}, ExitUsage},
		{"with --older-than", []string{id, "--older-than", "1h"}, ExitUsage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			save(t, id)
			out, err := runResumeClean(t, tc.args...)
			require.Error(t, err, out)
			assert.Equal(t, tc.code, ExitCode(err), "%v", err)
			assert.True(t, resume.StateExists(id), "a refused clean removes nothing")
		})
	}
}
