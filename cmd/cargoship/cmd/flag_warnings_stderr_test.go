package cmd

import (
	"bytes"
	"os"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRoot_DeprecatedFlagNoticeGoesToStderr pins #1341: cobra prints pflag's
// "Flag --x has been deprecated" with c.Print, which writes to the root's
// output, stdout, so `upload --json --interactive` printed the notice ahead of
// its JSON object and a script's parse failed. The notice now goes to stderr.
func TestRoot_DeprecatedFlagNoticeGoesToStderr(t *testing.T) {
	var stdout, stderr bytes.Buffer
	root := NewRootCmd(&stdout)
	root.SetErr(&stderr)
	// The missing arguments fail the command after its flags are parsed, so
	// nothing else runs.
	root.SetArgs([]string{"upload", "--interactive"})
	require.Error(t, root.Execute())
	assert.NotContains(t, stdout.String(), "deprecated", "a flag notice must not reach stdout")
	assert.Contains(t, stderr.String(), "Flag --interactive has been deprecated")
}

// TestRunWithJSONResult_RestoresStdoutOnPanic: runWithJSONResult points
// os.Stdout and the command's output at stderr while the upload runs, and puts
// both back even when run panics (#1341).
func TestRunWithJSONResult_RestoresStdoutOnPanic(t *testing.T) {
	realStdout := os.Stdout
	t.Cleanup(func() { os.Stdout = realStdout }) // so a failure here can't leak into other tests
	var out, errb bytes.Buffer
	c := &cobra.Command{Use: "x"}
	c.SetOut(&out)
	c.SetErr(&errb)
	func() {
		defer func() { _ = recover() }()
		_ = runWithJSONResult(c, &uploadResult{}, func() error { panic("boom") })
	}()
	assert.Same(t, realStdout, os.Stdout, "os.Stdout must be restored")
	assert.Same(t, &out, c.OutOrStdout(), "the command's output must be restored")
}
