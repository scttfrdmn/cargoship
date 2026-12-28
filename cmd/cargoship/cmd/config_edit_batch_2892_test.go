package cmd

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRefuseBatchFileArg pins #2892 review round 3: on Windows an editor
// that resolves to a .cmd or .bat file, as code --wait does to code.cmd, is
// run through cmd.exe, which reads the command line again, so a config path
// in C:\Users\R&D opened C:\Users\R in the editor, and cmd.exe tried to run
// D\.cargoship.yaml. Such a path is refused for a batch file, naming the
// character, and taken for an .exe, or off Windows.
func TestRefuseBatchFileArg(t *testing.T) {
	const code = `C:\Users\me\AppData\Local\Programs\Microsoft VS Code\bin\code.cmd`
	for _, c := range []string{"&", "|", "<", ">", "^", "%", "!", `"`, "(", ")"} {
		path := `C:\Users\R` + c + `D\.cargoship.yaml`
		for _, prog := range []string{code, `C:\tools\vim.bat`, `C:\tools\EDIT.CMD`, `C:\tools\Edit.Bat`} {
			err := refuseBatchFileArg("windows", prog, path)
			require.Error(t, err, "%s on %s", prog, path)
			for _, want := range []string{prog, "cmd.exe", strconv.Quote(c), path, ".exe"} {
				assert.Contains(t, err.Error(), want, "%s on %s", prog, path)
			}
		}
		assert.NoError(t, refuseBatchFileArg("windows", `C:\Program Files\Microsoft VS Code\Code.exe`, path), "an .exe, on %s", path)
		assert.NoError(t, refuseBatchFileArg("linux", code, path), "off Windows, on %s", path)
		assert.NoError(t, refuseBatchFileArg("darwin", code, path), "off Windows, on %s", path)
	}
	for _, path := range []string{`C:\Users\me dir\.cargoship.yaml`, `C:\Users\me\.config\cargoship\.cargoship.yml`, `.cargoship.yaml`} {
		assert.NoError(t, refuseBatchFileArg("windows", code, path), "a path with none of cmd.exe's characters: %s", path)
	}
	assert.True(t, strings.ContainsAny(`C:\Users\R&D`, cmdExeMeta))
}
