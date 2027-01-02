package resume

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
)

// rawStderr returns what fn wrote on the process's stderr.
func rawStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	orig := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = orig }()
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	fn()
	require.NoError(t, w.Close())
	return <-done
}

// TestListStates_ReturnsTheStatesItSkipsAndPrintsNothing pins #1906:
// ListStates printed a raw "Warning: failed to load state …" line on
// os.Stderr for each state file it couldn't load, on every call, and every
// ghostship cycle calls it. It returns them now, as do FindStateBySource and
// DetectInterruptedUpload, and CleanupOldStates writes them on its writer.
func TestListStates_ReturnsTheStatesItSkipsAndPrintsNothing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	const good, bad = "skipped-1906-good", "skipped-1906-bad"
	require.NoError(t, SaveState(&UploadState{UploadID: good, SourceDir: "/src", Bucket: "b", StartTime: time.Now(),
		Settings: &UploadSettings{}}))
	dir, err := GetStateDir()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, bad+StateFileExtension), []byte("{not json"), 0o600))

	checkSkipped := func(what string, skipped []SkippedState) {
		t.Helper()
		require.Len(t, skipped, 1, what)
		assert.Equal(t, bad, skipped[0].UploadID, what)
		assert.Error(t, skipped[0].Err, what)
		assert.Contains(t, skipped[0].String(), "upload "+bad+" can't be read, so it is skipped", what)
	}
	var warn bytes.Buffer
	raw := rawStderr(t, func() {
		for range 2 {
			states, skipped, err := ListStates()
			require.NoError(t, err)
			require.Len(t, states, 1)
			assert.Equal(t, good, states[0].UploadID)
			checkSkipped("ListStates", skipped)
		}
		found, skipped, err := FindStateBySource("/src", "b", "")
		require.NoError(t, err)
		require.NotNil(t, found)
		checkSkipped("FindStateBySource", skipped)
		_, skipped, err = DetectInterruptedUpload("/elsewhere", "b", "")
		require.NoError(t, err)
		checkSkipped("DetectInterruptedUpload", skipped)
		_, err = CleanupOldStates(24*time.Hour, &warn)
		require.NoError(t, err)
	})
	assert.Empty(t, raw, "nothing raw on the process's stderr")
	assert.Equal(t, 1, strings.Count(warn.String(), "upload "+bad+" can't be read, so it is skipped"),
		"CleanupOldStates warns on its writer, once:\n%s", warn.String())
}
