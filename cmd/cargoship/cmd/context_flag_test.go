package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	homedir "github.com/mitchellh/go-homedir"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runRootStdout runs the root command with args and returns what it printed
// on stdout.
func runRootStdout(t *testing.T, args ...string) string {
	t.Helper()
	var err error
	out := captureStdout(t, func() {
		root := NewRootCmd(&bytes.Buffer{})
		root.SetArgs(args)
		root.SetErr(&bytes.Buffer{})
		err = root.Execute()
	})
	require.NoError(t, err, "%v: %s", args, out)
	return out
}

// TestContextFlag_AppliesToOneInvocation pins #1315: the global --context flag
// called SwitchTo, which writes ~/.cargoship-context, so `--context repl` on
// one command switched every later command too, although the docs say the
// flag applies to one invocation. An explicit `context switch` still persists.
func TestContextFlag_AppliesToOneInvocation(t *testing.T) {
	freshHome(t)
	// go-homedir caches the first home it sees; drop the cache so the context
	// file lands in this test's home.
	homedir.Reset()
	t.Cleanup(homedir.Reset)
	home, err := homedir.Dir()
	require.NoError(t, err)
	file := filepath.Join(home, ".cargoship-context")

	assert.Contains(t, runRootStdout(t, "--context", "repl", "context"), "Current context: repl")
	assert.Contains(t, runRootStdout(t, "context"), "Current context: local",
		"--context repl on the previous command must not stick")
	if data, err := os.ReadFile(file); err == nil {
		assert.NotContains(t, string(data), `"repl"`, "--context must not write the context file")
	}

	// An explicit switch persists, and --context still overrides it for one
	// command only.
	runRootStdout(t, "context", "switch", "repl")
	assert.Contains(t, runRootStdout(t, "context"), "Current context: repl")
	show := runRootStdout(t, "--context", "local", "context", "show")
	assert.Contains(t, show, "Current:     local")
	assert.Contains(t, show, "Stored:      repl")
	assert.Contains(t, runRootStdout(t, "context"), "Current context: repl")

	// `context list` marks the context this command runs in.
	assert.Contains(t, runRootStdout(t, "--context", "local", "context", "list"), "* local")
}

// TestContextFlag_InvalidIsUsageError: an unknown --context names the valid
// ones and exits 2 from the context commands, which report the context.
func TestContextFlag_InvalidIsUsageError(t *testing.T) {
	freshHome(t)
	homedir.Reset()
	t.Cleanup(homedir.Reset)
	var err error
	captureStdout(t, func() {
		root := NewRootCmd(&bytes.Buffer{})
		root.SetArgs([]string{"--context", "agent", "context"})
		root.SetErr(&bytes.Buffer{})
		err = root.Execute()
	})
	require.Error(t, err)
	assert.Equal(t, ExitUsage, ExitCode(err))
	assert.ErrorContains(t, err, "local, repl")
}
