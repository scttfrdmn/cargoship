package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/config"
)

// editPinnedRun2709 isolates the test and makes path the file the run's
// initConfig pins, as the root's --config would, were it enabled: cfgFile is
// path.
func editPinnedRun2709(t *testing.T) string {
	t.Helper()
	unparseableConfigHome(t, "")
	path := filepath.Join(t.TempDir(), "c.yaml")
	prevCfg, prevFile := cfgFile, configFile
	cfgFile = path
	t.Cleanup(func() { cfgFile, configFile = prevCfg, prevFile })
	viper.Reset()
	t.Cleanup(viper.Reset)
	t.Cleanup(config.UnpinConfigFile)
	t.Setenv("VISUAL", "")
	return path
}

// TestConfigEdit_ChecksWhatTheEditorSaved pins #2709 review round 5: config
// --edit checked the file through LoadConfigFile, which, with the file the
// run pinned (initConfig), returned the bytes as they were before the
// editor ran. A save that every later command refuses passed, exit 0.
func TestConfigEdit_ChecksWhatTheEditorSaved(t *testing.T) {
	for _, tc := range []struct{ name, saved string }{
		{"unparseable YAML", "aws: [broken\n"},
		{"a magika.timeout of 0s", "magika:\n  timeout: 0s\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := editPinnedRun2709(t)
			require.NoError(t, os.WriteFile(path, []byte("aws:\n  region: us-west-2\n"), 0o600))
			t.Setenv("EDITOR", writeEditor(t, tc.saved))

			out, err := runRoot(t, "config", "--edit", "--file", path)
			require.Error(t, err, "the save was checked as the file was before the editor ran: %s", out)
			assert.Contains(t, err.Error(), "is not valid")
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		})
	}
}

// TestConfigEdit_ChecksTheFileItCreated pins #2709 review round 5: with no
// file at the path when the run pinned it, config --edit creates the
// example there, and checked the pin, the file absent, so it refused the
// example it had just written.
func TestConfigEdit_ChecksTheFileItCreated(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in editor is a POSIX shell script")
	}
	path := editPinnedRun2709(t)
	editCopiesInTestDir(t)
	editor := filepath.Join(t.TempDir(), "editor.sh")
	require.NoError(t, os.WriteFile(editor, []byte("#!/bin/sh\nexit 0\n"), 0o700)) // saves nothing
	t.Setenv("EDITOR", editor)

	out, err := runRoot(t, "config", "--edit", "--file", path)
	require.NoError(t, err, "the example config --edit created was refused: %s", out)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, config.GenerateExampleConfig(), string(data))
}

// TestConfigEdit_WritesNothingSwappedInWhileTheEditorRuns pins #2709 review
// round 6, 2. config --edit checked ./.cargoship.yaml, then had the editor
// edit it in place. A symbolic link or a hard link put there after the
// check, while the editor ran, had the editor's save written into the file
// it links to, one of the user's own files. Where another user can change
// the file's directory (round 7, 1: only there), the editor edits a private
// copy now. The copy is written back only while the path is the file the
// edit started from, holding the bytes it did. Otherwise the command
// refuses, keeping the edit, and writes nothing.
func TestConfigEdit_WritesNothingSwappedInWhileTheEditorRuns(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in editor is a POSIX shell script")
	}
	const original, edited, victimText = "aws:\n  region: us-west-2\n", "aws:\n  region: eu-west-1\n", "victim: true\n"
	for _, tc := range []struct {
		name string
		// swap is the shell command run while the editor runs, given the
		// config file's path and the victim's.
		swap string
		// file is whether the config is named with --file, outside the
		// working directory, and is a link to the file it starts as.
		file bool
		link bool
		want string
	}{
		{name: "a symbolic link", swap: "rm -f '%[1]s' && ln -s '%[2]s' '%[1]s'", link: true,
			want: "is a symbolic link"},
		{name: "a hard link", swap: "rm -f '%[1]s' && ln '%[2]s' '%[1]s'", link: true, want: "hard links"},
		{name: "another file", swap: "cp '%[2]s' '%[1]s.new' && mv -f '%[1]s.new' '%[1]s'",
			want: "is another file than when you started editing it"},
		{name: "bytes changed in place", swap: "printf 'aws: {}\\n' > '%[1]s'", want: "changed while you edited it"},
		{name: "a --file link pointed elsewhere", file: true, swap: "ln -sf '%[2]s' '%[1]s'",
			want: "is another file than when you started editing it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			unparseableConfigHome(t, "")
			t.Setenv("VISUAL", "")
			editCopiesInTestDir(t)
			cwd, err := os.Getwd()
			require.NoError(t, err)
			shareEditDir(t, cwd)
			victim := filepath.Join(t.TempDir(), "victim.yaml")
			require.NoError(t, os.WriteFile(victim, []byte(victimText), 0o600))
			path, args := filepath.Join(cwd, ".cargoship.yaml"), []string{"config", "--edit"}
			if tc.file {
				dir := shareEditDir(t, t.TempDir())
				target := filepath.Join(dir, "real.yaml")
				require.NoError(t, os.WriteFile(target, []byte(original), 0o600))
				path = filepath.Join(dir, "cargoship.yaml")
				require.NoError(t, os.Symlink(target, path))
				args = append(args, "--file", path)
			} else {
				require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
			}
			src := filepath.Join(t.TempDir(), "edited.yaml")
			require.NoError(t, os.WriteFile(src, []byte(edited), 0o600))
			editor := filepath.Join(t.TempDir(), "editor.sh")
			script := "#!/bin/sh\n" + fmt.Sprintf(tc.swap, path, victim) + " && cat '" + src + "' > \"$1\"\n"
			require.NoError(t, os.WriteFile(editor, []byte(script), 0o700))
			t.Setenv("EDITOR", editor)

			out, err := runRoot(t, args...)
			got, rerr := os.ReadFile(victim)
			require.NoError(t, rerr)
			assert.Equal(t, victimText, string(got), "the edit was written into the file swapped in")
			require.Error(t, err, "the edit was taken: %s", out)
			assert.Contains(t, err.Error(), tc.want)
			assert.Contains(t, err.Error(), "your edit is kept at ")
			assert.Equal(t, tc.link, errors.Is(err, config.ErrLinkedConfig), "%v", err)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			if tc.link {
				return
			}
			got, rerr = os.ReadFile(path)
			require.NoError(t, rerr)
			assert.NotEqual(t, edited, string(got), "the edit was written over the file swapped in")
		})
	}

	// A file put at the path while the editor ran, where there was none.
	t.Run("a file created", func(t *testing.T) {
		unparseableConfigHome(t, "")
		t.Setenv("VISUAL", "")
		editCopiesInTestDir(t)
		path := filepath.Join(shareEditDir(t, t.TempDir()), "new.yaml")
		src := filepath.Join(t.TempDir(), "edited.yaml")
		require.NoError(t, os.WriteFile(src, []byte(edited), 0o600))
		editor := filepath.Join(t.TempDir(), "editor.sh")
		script := "#!/bin/sh\nprintf 'aws: {}\\n' > '" + path + "' && cat '" + src + "' > \"$1\"\n"
		require.NoError(t, os.WriteFile(editor, []byte(script), 0o700))
		t.Setenv("EDITOR", editor)

		out, err := runRoot(t, "config", "--edit", "--file", path)
		require.Error(t, err, "the edit was taken: %s", out)
		assert.Contains(t, err.Error(), "was created while you edited it")
		got, rerr := os.ReadFile(path)
		require.NoError(t, rerr)
		assert.Equal(t, "aws: {}\n", string(got))
	})
}

// TestConfigEdit_LeavesTheFileWhenTheEditIsInvalid pins #2709 review round
// 6, 2: an edit of a private copy that isn't valid isn't written, and is
// kept where the error says. The editor saved it into the file, which every
// later command then refused. A file edited in place (round 7, 1) is left
// as saved, and the error says so, as v0.54.0's did.
func TestConfigEdit_LeavesTheFileWhenTheEditIsInvalid(t *testing.T) {
	editPinnedRun2709(t)
	path := filepath.Join(shareEditDir(t, t.TempDir()), "c.yaml") // a private copy (round 7, 1)
	const original = "aws:\n  region: us-west-2\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	t.Setenv("EDITOR", writeEditor(t, "aws: [broken\n"))

	_, err := runRoot(t, "config", "--edit", "--file", path)
	require.Error(t, err)
	got, rerr := os.ReadFile(path)
	require.NoError(t, rerr)
	assert.Equal(t, original, string(got), "the invalid edit was saved")
	_, copyPath, ok := strings.Cut(err.Error(), "your edit is kept at ")
	require.True(t, ok, "%v", err)
	kept, rerr := os.ReadFile(copyPath)
	require.NoError(t, rerr, "the edit wasn't kept where the error says")
	assert.Equal(t, "aws: [broken\n", string(kept))
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(copyPath)) })
	info, rerr := os.Stat(filepath.Dir(copyPath))
	require.NoError(t, rerr)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm(), "the copy's directory is the user's alone")
}

// shareEditDir has others able to write to dir, a directory of the test's,
// so config --edit edits a private copy of a file in it (config.ConfigEdit),
// and returns it.
func shareEditDir(t *testing.T, dir string) string {
	t.Helper()
	require.NoError(t, os.Chmod(dir, 0o777))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	return dir
}

// TestConfigEdit_AnEditorThatReturnsAtOnceSavesIntoTheFile pins #2709
// review round 7, 1. Round 6 had the editor edit a private copy always. An
// editor that returns at once, as code, gvim and subl do unless told to
// wait, left the copy unchanged, so the command threw it away, and the save
// that came after went nowhere. In a home only you can change, the editor
// edits the file itself again, so that save lands in it, and the command
// warns that it didn't check it.
func TestConfigEdit_AnEditorThatReturnsAtOnceSavesIntoTheFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in editor is a POSIX shell script")
	}
	const original, edited = "aws:\n  region: us-west-2\n", "aws:\n  region: eu-west-1\n"
	path := unparseableConfigHome(t, original)
	t.Setenv("VISUAL", "")
	editCopiesInTestDir(t)
	src := filepath.Join(t.TempDir(), "edited.yaml")
	require.NoError(t, os.WriteFile(src, []byte(edited), 0o600))
	editor := filepath.Join(t.TempDir(), "editor.sh")
	script := "#!/bin/sh\n( sleep 1 && cat '" + src + "' > \"$1\" ) </dev/null >/dev/null 2>&1 &\nexit 0\n"
	require.NoError(t, os.WriteFile(editor, []byte(script), 0o700))
	t.Setenv("EDITOR", editor)

	out, err := runRootAll(t, "config", "--edit")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Warning: the editor returned ")
	assert.Contains(t, out, `"code --wait", "gvim -f" or "subl -w"`)
	assert.Eventually(t, func() bool {
		got, err := os.ReadFile(path)
		return err == nil && string(got) == edited
	}, 20*time.Second, 50*time.Millisecond, "the save the editor made once it returned went nowhere")
}

// TestConfigEdit_KeepsTheCopyWhenTheEditorReturnsAtOnce pins #2709 review
// round 7, 1 for a private copy. An editor that returns at once with the
// copy unchanged may not have saved yet. The copy is kept, not thrown away,
// and the command fails, saying where it is and how to have the editor wait.
func TestConfigEdit_KeepsTheCopyWhenTheEditorReturnsAtOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in editor is a POSIX shell script")
	}
	const original = "aws:\n  region: us-west-2\n"
	unparseableConfigHome(t, "")
	t.Setenv("VISUAL", "")
	editCopiesInTestDir(t)
	path := filepath.Join(shareEditDir(t, t.TempDir()), "shared.yaml")
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	editor := filepath.Join(t.TempDir(), "editor.sh")
	require.NoError(t, os.WriteFile(editor, []byte("#!/bin/sh\nexit 0\n"), 0o700))
	t.Setenv("EDITOR", editor)

	out, err := runRootAll(t, "config", "--edit", "--file", path)
	require.Error(t, err, "the unchanged copy was taken: %s", out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, out, "Opening a private copy of "+path)
	assert.Contains(t, err.Error(), "it may have returned before you saved")
	assert.Contains(t, err.Error(), `"code --wait", "gvim -f" or "subl -w"`)
	_, copyPath, ok := strings.Cut(err.Error(), "The copy is kept at ")
	require.True(t, ok, "%v", err)
	copyPath, _, _ = strings.Cut(copyPath, ", but what")
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(copyPath)) })
	kept, rerr := os.ReadFile(copyPath)
	require.NoError(t, rerr, "the copy was thrown away")
	assert.Equal(t, original, string(kept))
	got, rerr := os.ReadFile(path)
	require.NoError(t, rerr)
	assert.Equal(t, original, string(got))
}

// TestConfigEdit_AnInvalidEditInPlaceIsLeftAsSaved pins #2709 review round
// 7, 1: a file the editor edits itself is checked once it returns. An
// invalid save stays, as there is nothing to undo it with, and the command
// fails, naming the problem, as v0.54.0 did.
func TestConfigEdit_AnInvalidEditInPlaceIsLeftAsSaved(t *testing.T) {
	path := editPinnedRun2709(t)
	require.NoError(t, os.WriteFile(path, []byte("aws:\n  region: us-west-2\n"), 0o600))
	t.Setenv("EDITOR", writeEditor(t, "aws: [broken\n"))

	out, err := runRootAll(t, "config", "--edit", "--file", path)
	require.Error(t, err)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, out, "Opening "+path+" with ")
	assert.Contains(t, err.Error(), "the edited configuration "+path+" is not valid, and was left as saved")
	got, rerr := os.ReadFile(path)
	require.NoError(t, rerr)
	assert.Equal(t, "aws: [broken\n", string(got))
}

// TestConfigEdit_TakesAnEditorWithArguments pins #2709 review round 7, 1:
// the waiting forms the warnings suggest, such as EDITOR="code --wait",
// have arguments. EDITOR was run as one program name, so they failed. It is
// run by sh now, as git runs it, so a path with spaces in it can be quoted,
// and the file is passed as an argument.
func TestConfigEdit_TakesAnEditorWithArguments(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in editor is a POSIX shell script")
	}
	path := editPinnedRun2709(t)
	require.NoError(t, os.WriteFile(path, []byte("aws:\n  region: us-west-2\n"), 0o600))
	record := filepath.Join(t.TempDir(), "args")
	editor := filepath.Join(t.TempDir(), "my editor.sh")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + record + "'\n"
	require.NoError(t, os.WriteFile(editor, []byte(script), 0o700))
	t.Setenv("EDITOR", "'"+editor+"' --wait")

	out, err := runRoot(t, "config", "--edit", "--file", path)
	require.NoError(t, err, out)
	got, rerr := os.ReadFile(record)
	require.NoError(t, rerr, "the editor never ran")
	assert.Equal(t, "--wait\n"+path+"\n", string(got))
}
