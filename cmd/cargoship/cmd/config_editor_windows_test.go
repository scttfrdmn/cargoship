//go:build windows

package cmd

import (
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
		name, args, err := editorArgs(tc.editor, path)
		require.NoError(t, err, tc.editor)
		assert.Equal(t, tc.name, name, tc.editor)
		assert.Equal(t, tc.args, args, tc.editor)
	}

	// A program named as a whole is run as that program, as before.
	cmd, err := editorCommand("notepad", path)
	require.NoError(t, err)
	assert.Equal(t, []string{"notepad", path}, cmd.Args)
}
