package cmd

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runProfileCollect3024 runs `profile collect ARGS...` and returns its error.
func runProfileCollect3024(t *testing.T, args ...string) error {
	t.Helper()
	var err error
	captureStdout(t, func() {
		c := NewProfileCmd()
		c.SetOut(io.Discard)
		c.SetErr(io.Discard)
		c.SetArgs(append([]string{"collect"}, args...))
		err = c.Execute()
	})
	return err
}

// TestProfileCollect_FailedProfileFails_3024 pins #3024: a profile that
// couldn't be collected was logged and the command exited 0, and with every
// one failed it said "No profile types selected". `--memory` into a
// directory it can't write, and `--cpu` while CPU profiling is already on
// (`cargoship --cpu-profile profile collect --cpu`), each exited 0, the
// second leaving an empty cpu-*.prof. Each now fails, exit 1, naming the
// profile, and leaves no file of it.
func TestProfileCollect_FailedProfileFails_3024(t *testing.T) {
	t.Run("an output dir it can't write", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("a directory's mode bits don't stop a write on Windows")
		}
		dir := t.TempDir()
		require.NoError(t, os.Chmod(dir, 0o500))
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		if f, err := os.Create(filepath.Join(dir, "probe")); err == nil { // root writes anyway
			_ = f.Close()
			t.Skip("the directory is writable to this user")
		}
		err := runProfileCollect3024(t, "--memory", "--goroutine", "--output-dir", dir)
		require.Error(t, err, "every profile failed, and collect exited 0")
		assert.Equal(t, ExitError, ExitCode(err))
		assert.Contains(t, err.Error(), "Memory")
		assert.Contains(t, err.Error(), "Goroutine")
	})

	t.Run("CPU profiling already on", func(t *testing.T) {
		held, err := os.CreateTemp(t.TempDir(), "held-*.prof")
		require.NoError(t, err)
		require.NoError(t, pprof.StartCPUProfile(held))
		defer func() {
			pprof.StopCPUProfile()
			_ = held.Close()
		}()
		dir := t.TempDir()
		err = runProfileCollect3024(t, "--cpu", "--goroutine", "--duration", "1", "--output-dir", dir)
		require.Error(t, err, "the CPU profile failed, and collect exited 0")
		assert.Equal(t, ExitError, ExitCode(err))
		assert.Contains(t, err.Error(), "CPU")
		assert.NotContains(t, err.Error(), "Goroutine", "the goroutine profile was collected")
		cpu, gerr := filepath.Glob(filepath.Join(dir, "cpu-*.prof"))
		require.NoError(t, gerr)
		assert.Empty(t, cpu, "the failed CPU profile's empty file is left behind")
		goroutine, gerr := filepath.Glob(filepath.Join(dir, "goroutine-*.prof"))
		require.NoError(t, gerr)
		assert.Len(t, goroutine, 1, "the profile that worked is kept")
	})
}
