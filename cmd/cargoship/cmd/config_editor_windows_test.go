//go:build windows

package cmd

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestEditorArgs_SplitsAsWindowsDoes pins #2892 on Windows, which has no
// shell that reads git's form: an EDITOR or VISUAL with arguments is split
// into words as Windows splits a command line, a quoted program path kept
// whole, and the file is passed after them as one argument. It was run as
// one program's name, which failed.
func TestEditorArgs_SplitsAsWindowsDoes(t *testing.T) {
	const path = `C:\Users\me dir\.cargoship.yaml`
	for _, tc := range []struct {
		editor string
		name   string
		args   []string
	}{
		{`code --wait`, "code", []string{"--wait", path}},
		{`"C:\Program Files\Microsoft VS Code\bin\code.cmd" --wait`, `C:\Program Files\Microsoft VS Code\bin\code.cmd`,
			[]string{"--wait", path}},
		{`notepad++.exe -multiInst -nosession`, "notepad++.exe", []string{"-multiInst", "-nosession", path}},
		{`subl -w --title "two words"`, "subl", []string{"-w", "--title", "two words", path}},
	} {
		name, args := editorArgs(tc.editor, path)
		assert.Equal(t, tc.name, name, tc.editor)
		assert.Equal(t, tc.args, args, tc.editor)
	}

	// A program named as a whole is run as that program, as before.
	cmd, _, err := editorCommand("notepad", path, exec.Command)
	require.NoError(t, err)
	assert.Equal(t, []string{"notepad", path}, cmd.Args)
}

// TestConfigEdit_ASplitEditorNotFoundCreatesNoConfig pins #2892 review round
// 6 on Windows: an editor with arguments is split into words, and
// exec.Command looks the first up itself, keeping what went wrong in
// cmd.Err, which only cmd.Run returned, after the example config was
// created. So an editor not installed, or found only in the working
// directory, left the unedited example for every later command to read.
func TestConfigEdit_ASplitEditorNotFoundCreatesNoConfig(t *testing.T) {
	isolatedHome(t)
	target := filepath.Join(t.TempDir(), "cargoship.yaml")
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", "cargoship-no-such-editor-2892 --wait")
	prev := configFile
	configFile = target
	t.Cleanup(func() { configFile = prev })

	var err error
	out := captureStdout(t, func() { err = editConfig() })
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "editor not run")
	assert.ErrorIs(t, err, exec.ErrNotFound)
	assert.NoFileExists(t, target, "a refused editor left the example config:\n%s", out)
}
