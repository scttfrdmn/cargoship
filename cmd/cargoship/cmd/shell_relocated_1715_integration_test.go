//go:build integration

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runShellWith runs shell with args, its commands read from input, and
// returns what it printed.
func runShellWith(t *testing.T, input string, args ...string) (string, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "commands")
	require.NoError(t, os.WriteFile(p, []byte(input), 0o600))
	in, err := os.Open(p)
	require.NoError(t, err)
	orig := os.Stdin
	os.Stdin = in
	defer func() { os.Stdin = orig; _ = in.Close() }()
	c := NewShellCmd()
	c.SetArgs(append(args, "--region", testRegion))
	c.SilenceUsage = true
	var runErr error
	out := captureStdout(t, func() { runErr = c.Execute() })
	return out, runErr
}

// TestShell_AllowRelocatedOpensACopy pins #1715 item 1: shell opened an upload
// with allowRelocated false, and had no --allow-relocated, so an upload copied
// or moved here, whose manifest records another upload ID, couldn't be opened
// at all, though restore, browse and download read it with the flag. With
// it, shell reads the copy's own objects.
func TestShell_AllowRelocatedOpensACopy(t *testing.T) {
	e := newUploadEmulator(t)
	a, _ := e.uploadChunked(t, "p")
	urlB := e.copyUploadAs(t, "p", a.UploadID, copiedUploadID)

	out, err := runShellWith(t, "exit\n", urlB)
	require.Error(t, err, "shell read a copy as the upload it records:\n%s", out)
	assert.ErrorContains(t, err, "--allow-relocated", "the refusal names the flag")

	out, err = runShellWith(t, "cat a.txt\nexit\n", urlB, "--allow-relocated")
	require.NoError(t, err, out)
	assert.Contains(t, out, "cargoship-test 1310 output a", "cat reads the copy's file")

	// From the copy's objects: with the original's gone, it still reads.
	e.deleteKeys(t, e.keys(t, "p/uploads/"+a.UploadID)...)
	out, err = runShellWith(t, "cat a.txt\nexit\n", urlB, "--allow-relocated")
	require.NoError(t, err, out)
	assert.Contains(t, out, "cargoship-test 1310 output a", "cat reads the copy's own objects")
}
