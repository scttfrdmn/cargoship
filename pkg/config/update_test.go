package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWriteConfigSections_MergesAndKeeps pins #909's writer: only the named
// sections change, merged key by key, so unknown keys, other sections and
// comments survive, and the original is kept as .bak.
func TestWriteConfigSections_MergesAndKeeps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.yaml")
	orig := `# top comment
aws:
  region: eu-west-1 # keep this note
  custom_endpoint_note: lab   # not a Config field
cost_control:
  budgets: [genome]
`
	require.NoError(t, os.WriteFile(path, []byte(orig), 0o640))

	cfg := DefaultConfig()
	cfg.AWS.Region = "us-west-2"
	cfg.Logging.Level = "debug"
	backup, err := WriteConfigSections(path, cfg, []string{"aws", "logging"})
	require.NoError(t, err)
	assert.Equal(t, path+".bak", backup)

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	s := string(got)
	assert.Contains(t, s, "region: us-west-2")
	assert.Contains(t, s, "# keep this note", "a replaced value keeps its comment")
	assert.Contains(t, s, "custom_endpoint_note: lab", "unknown keys inside a section survive")
	assert.Contains(t, s, "# top comment")
	assert.Contains(t, s, "cost_control:")
	assert.Contains(t, s, "level: debug", "a missing section is added")
	assert.NotContains(t, s, "storage:", "sections not named are not written")

	bak, err := os.ReadFile(backup)
	require.NoError(t, err)
	assert.Equal(t, orig, string(bak))
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o640), fi.Mode().Perm())
	}

	cfg2, err := ReadConfigFile(path)
	require.NoError(t, err)
	assert.Equal(t, "us-west-2", cfg2.AWS.Region)
	assert.Equal(t, "debug", cfg2.Logging.Level)
}

func TestWriteConfigSections_RefusesWhatItCannotMerge(t *testing.T) {
	for name, content := range map[string]string{
		"invalid YAML":    "aws: [broken",
		"not a mapping":   "- a\n- b\n",
		"scalar document": "just text\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "c.yaml")
			require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
			_, err := WriteConfigSections(path, DefaultConfig(), []string{"aws"})
			require.Error(t, err)
			assert.True(t, strings.Contains(err.Error(), "unchanged"), err.Error())
			got, rerr := os.ReadFile(path)
			require.NoError(t, rerr)
			assert.Equal(t, content, string(got))
			_, serr := os.Stat(path + ".bak")
			assert.True(t, os.IsNotExist(serr))
		})
	}
}

func TestWriteConfigSections_EmptyFileAndNewFile(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.yaml")
	require.NoError(t, os.WriteFile(empty, nil, 0o600))
	_, err := WriteConfigSections(empty, DefaultConfig(), []string{"aws"})
	require.NoError(t, err)
	got, err := os.ReadFile(empty)
	require.NoError(t, err)
	assert.Contains(t, string(got), "aws:")

	fresh := filepath.Join(dir, "nested", "new.yaml")
	backup, err := WriteConfigSections(fresh, DefaultConfig(), []string{"aws"})
	require.NoError(t, err)
	assert.Empty(t, backup)
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(fresh)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	}
}

func TestReadConfigFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.yaml")
	require.NoError(t, os.WriteFile(path, []byte("aws:\n  region: ap-south-1\n"), 0o600))
	t.Setenv("CARGOSHIP_AWS_REGION", "from-env")
	cfg, err := ReadConfigFile(path)
	require.NoError(t, err)
	assert.Equal(t, "ap-south-1", cfg.AWS.Region, "the file, not the environment")
	assert.Equal(t, DefaultConfig().Upload.ChunkSize, cfg.Upload.ChunkSize, "defaults fill the rest")

	_, err = ReadConfigFile(filepath.Join(t.TempDir(), "missing.yaml"))
	require.Error(t, err)
}

func TestWriteConfigSections_FilesystemErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission and rename semantics differ on Windows")
	}
	dir := t.TempDir()

	// The path is a directory: reading it fails, nothing is written.
	asDir := filepath.Join(dir, "is-a-dir")
	require.NoError(t, os.Mkdir(asDir, 0o755))
	_, err := WriteConfigSections(asDir, DefaultConfig(), []string{"aws"})
	require.Error(t, err)

	// The parent is a file: the directory can't be created.
	parentFile := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(parentFile, nil, 0o600))
	_, err = WriteConfigSections(filepath.Join(parentFile, "c.yaml"), DefaultConfig(), []string{"aws"})
	require.Error(t, err)

	// An unwritable directory: the temporary file can't be created, and the
	// existing file is left as it was.
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	ro := filepath.Join(dir, "ro")
	require.NoError(t, os.Mkdir(ro, 0o755))
	existing := filepath.Join(ro, "c.yaml")
	require.NoError(t, os.WriteFile(existing, []byte("aws:\n  region: x\n"), 0o600))
	require.NoError(t, os.Chmod(ro, 0o500))
	t.Cleanup(func() { _ = os.Chmod(ro, 0o755) })
	_, err = WriteConfigSections(existing, DefaultConfig(), []string{"aws"})
	require.Error(t, err)
	got, rerr := os.ReadFile(existing)
	require.NoError(t, rerr)
	assert.Equal(t, "aws:\n  region: x\n", string(got))
}

func TestWriteFileAtomic_RenameOntoDirectoryFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("rename semantics differ on Windows")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	require.NoError(t, os.Mkdir(target, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(target, "keep"), nil, 0o600))
	require.Error(t, writeFileAtomic(target, []byte("x"), 0o600, nil))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 1, "the temporary file is removed on failure")
}

func TestReadConfigFile_InvalidYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.yaml")
	require.NoError(t, os.WriteFile(path, []byte("aws: [broken"), 0o600))
	_, err := ReadConfigFile(path)
	require.Error(t, err)
}

// TestConfigEdit_WritesTheFileItself pins #2709 review round 6, 2:
// config --edit writes the edit into the file it started from, through a
// handle checked to be that file, so the file keeps its owner, its mode and
// the rest of what it is. Renamed over by a new file, a file sudo
// cargoship config --edit wrote was root's, and every later run without
// sudo skipped it, as a file another user owns.
func TestConfigEdit_WritesTheFileItself(t *testing.T) {
	isolate(t)
	editCopiesIn(t, t.TempDir())
	t.Cleanup(UnpinConfigFile)
	p := filepath.Join(sharedTestDir(t), ".cargoship.yaml")
	require.NoError(t, os.WriteFile(p, []byte("aws:\n  region: us-west-2\n"), 0o600))
	require.NoError(t, os.Chmod(p, 0o640))
	before, err := os.Stat(p)
	require.NoError(t, err)

	e, err := StartConfigEdit(p, "")
	require.NoError(t, err)
	require.True(t, e.Private)
	require.NoError(t, os.WriteFile(e.Edited, []byte("aws:\n  region: ap-south-1\n"), 0o600))
	_, err = e.Finish(time.Minute)
	require.NoError(t, err)

	after, err := os.Stat(p)
	require.NoError(t, err)
	data, err := os.ReadFile(p)
	require.NoError(t, err)
	assert.Equal(t, "aws:\n  region: ap-south-1\n", string(data))
	assert.True(t, os.SameFile(before, after), "the edit was written to a new file renamed over the old one")
	if runtime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(0o640), after.Mode().Perm())
	}
	_, err = os.Stat(filepath.Dir(e.Edited))
	assert.ErrorIs(t, err, os.ErrNotExist, "the copy was left behind")
}

// TestConfigEdit_RefusesAndKeepsTheEdit pins #2709 review round 6, 2:
// ConfigEdit.Finish writes nothing, and keeps the edit where its error says,
// when the edit isn't valid, or the file isn't the one the edit started
// from: its bytes changed, another file is there, it is gone, or one is
// there where there was none.
func TestConfigEdit_RefusesAndKeepsTheEdit(t *testing.T) {
	const original, edited, other = "aws:\n  region: us-west-2\n", "aws:\n  region: ap-south-1\n", "aws: {}\n"
	for _, tc := range []struct {
		name   string
		copy   string
		absent bool
		// meanwhile is done to the file at p while the edit runs.
		meanwhile func(t *testing.T, p string)
		want      string
		// left is what p holds after, or "" for no file there.
		left string
	}{
		{name: "an invalid edit", copy: "aws: [broken\n", want: "is not valid", left: original},
		{name: "its bytes changed", meanwhile: func(t *testing.T, p string) {
			require.NoError(t, os.WriteFile(p, []byte(other), 0o600))
		}, want: "changed while you edited it", left: other},
		// Its bytes, in another file renamed over it: both are there at
		// once, so the two can't share an inode.
		{name: "another file", meanwhile: func(t *testing.T, p string) {
			require.NoError(t, os.WriteFile(p+".new", []byte(original), 0o600))
			require.NoError(t, os.Rename(p+".new", p))
		}, want: "is another file than when you started editing it", left: original},
		{name: "the file removed", meanwhile: func(t *testing.T, p string) {
			require.NoError(t, os.Remove(p))
		}, want: "can't be opened"},
		{name: "a file created", absent: true, meanwhile: func(t *testing.T, p string) {
			require.NoError(t, os.WriteFile(p, []byte(other), 0o600))
		}, want: "was created while you edited it", left: other},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			editCopiesIn(t, t.TempDir())
			t.Cleanup(UnpinConfigFile)
			p := filepath.Join(sharedTestDir(t), "edited.yaml")
			if !tc.absent {
				require.NoError(t, os.WriteFile(p, []byte(original), 0o600))
			}
			e, err := StartConfigEdit(p, original)
			require.NoError(t, err)
			assert.Equal(t, tc.absent, e.Created)
			copyText := tc.copy
			if copyText == "" {
				copyText = edited
			}
			require.NoError(t, os.WriteFile(e.Edited, []byte(copyText), 0o600))
			if tc.meanwhile != nil {
				tc.meanwhile(t, p)
			}

			_, err = e.Finish(time.Minute)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.True(t, strings.HasSuffix(err.Error(), "; your edit is kept at "+e.Edited), "%v", err)
			kept, rerr := os.ReadFile(e.Edited)
			require.NoError(t, rerr, "the edit wasn't kept")
			assert.Equal(t, copyText, string(kept))
			got, rerr := os.ReadFile(p)
			if tc.left == "" {
				assert.ErrorIs(t, rerr, os.ErrNotExist)
				return
			}
			require.NoError(t, rerr)
			assert.Equal(t, tc.left, string(got))
		})
	}
}

// TestConfigEdit_WritesANewFileAndLeavesAnUnchangedOne pins the rest of
// #2709 review round 6, 2's ConfigEdit: a new file is written once its edit
// is valid, 0600; a copy with the file's own bytes writes nothing; Discard
// removes the copy; and an edit that can't make its copy doesn't start.
func TestConfigEdit_WritesANewFileAndLeavesAnUnchangedOne(t *testing.T) {
	const original, edited = "aws:\n  region: us-west-2\n", "aws:\n  region: ap-south-1\n"
	setUp := func(t *testing.T) string {
		t.Helper()
		isolate(t)
		editCopiesIn(t, t.TempDir())
		t.Cleanup(UnpinConfigFile)
		return filepath.Join(sharedTestDir(t), "edited.yaml")
	}

	t.Run("a new file", func(t *testing.T) {
		p := setUp(t)
		e, err := StartConfigEdit(p, original)
		require.NoError(t, err)
		require.True(t, e.Created)
		_, err = os.Stat(p)
		require.ErrorIs(t, err, os.ErrNotExist, "the file was created before the edit was")
		start, err := os.ReadFile(e.Edited)
		require.NoError(t, err)
		assert.Equal(t, original, string(start), "the copy doesn't start from the text given")
		require.NoError(t, os.WriteFile(e.Edited, []byte(edited), 0o600))
		_, err = e.Finish(time.Minute)
		require.NoError(t, err)
		got, err := os.ReadFile(p)
		require.NoError(t, err)
		assert.Equal(t, edited, string(got))
		if runtime.GOOS != "windows" {
			info, err := os.Stat(p)
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
		}
		_, err = os.Stat(filepath.Dir(e.Edited))
		assert.ErrorIs(t, err, os.ErrNotExist, "the copy was left behind")
	})

	t.Run("an unchanged copy", func(t *testing.T) {
		p := setUp(t)
		require.NoError(t, os.WriteFile(p, []byte(original), 0o600))
		e, err := StartConfigEdit(p, "")
		require.NoError(t, err)
		require.False(t, e.Created)
		// Read-only now: a write, even of the same bytes, would fail.
		require.NoError(t, os.Chmod(p, 0o400))
		t.Cleanup(func() { _ = os.Chmod(p, 0o600) })
		_, err = e.Finish(time.Minute)
		require.NoError(t, err)
		got, err := os.ReadFile(p)
		require.NoError(t, err)
		assert.Equal(t, original, string(got))
	})

	t.Run("Discard", func(t *testing.T) {
		p := setUp(t)
		e, err := StartConfigEdit(p, original)
		require.NoError(t, err)
		e.Discard()
		_, err = os.Stat(filepath.Dir(e.Edited))
		assert.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("no private copy", func(t *testing.T) {
		p := setUp(t)
		require.NoError(t, os.WriteFile(p, []byte(original), 0o600))
		editCopiesIn(t, filepath.Join(t.TempDir(), "missing"))
		_, err := StartConfigEdit(p, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "make a private copy of "+p)
	})
}

// editCopiesIn has ConfigEdit make its private copies, which it keeps on a
// refusal, in dir: os.TempDir reads TMPDIR on Unix, and TMP, then TEMP, on
// Windows.
func editCopiesIn(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("TMPDIR", dir)
	t.Setenv("TMP", dir)
	t.Setenv("TEMP", dir)
}

// sharedTestDir is a directory others can write to, where ConfigEdit edits
// a private copy (sharedDir). Windows edits the file itself.
func sharedTestDir(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("config --edit edits the file itself on Windows (sharedDir)")
	}
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o777))
	return dir
}

// TestConfigEdit_EditsTheFileItselfWhereOnlyYouCanWrite pins #2709 review
// round 7, 1. Round 6 had the editor edit a private copy always. An editor
// that returns before you save, as code, gvim and subl do unless told to
// wait, left the copy unchanged, so it was thrown away, and the save after
// it went nowhere. In a directory only you can change, as your home is, the
// editor edits the file itself again, as v0.54.0 had it, so its save lands
// whenever it comes.
//
// The file is checked once the editor returns. An invalid one is left as
// saved, and the error says why. One left unchanged after a quick return
// gets a note. A new file is created, 0600, before the editor runs.
func TestConfigEdit_EditsTheFileItselfWhereOnlyYouCanWrite(t *testing.T) {
	const original, edited = "aws:\n  region: us-west-2\n", "aws:\n  region: ap-south-1\n"
	start := func(t *testing.T, text string) (*ConfigEdit, string) {
		t.Helper()
		home, _ := isolate(t)
		editCopiesIn(t, t.TempDir())
		t.Cleanup(UnpinConfigFile)
		p := filepath.Join(home, ".cargoship.yaml")
		if text != "" {
			require.NoError(t, os.WriteFile(p, []byte(text), 0o600))
		}
		e, err := StartConfigEdit("", original)
		require.NoError(t, err)
		require.False(t, e.Private, "a private copy of a file in a directory only you can change")
		require.Equal(t, p, e.Edited)
		return e, p
	}

	t.Run("an edit", func(t *testing.T) {
		e, p := start(t, original)
		require.NoError(t, os.WriteFile(p, []byte(edited), 0o600))
		note, err := e.Finish(time.Millisecond)
		require.NoError(t, err)
		assert.Empty(t, note, "a note for an edit the editor saved")
		got, err := os.ReadFile(p)
		require.NoError(t, err)
		assert.Equal(t, edited, string(got))
	})
	t.Run("an invalid edit", func(t *testing.T) {
		e, p := start(t, original)
		require.NoError(t, os.WriteFile(p, []byte("aws: [broken\n"), 0o600))
		_, err := e.Finish(time.Minute)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "the edited configuration "+p+" is not valid, and was left as saved")
	})
	t.Run("a quick return, unchanged", func(t *testing.T) {
		e, p := start(t, original)
		note, err := e.Finish(100 * time.Millisecond)
		require.NoError(t, err)
		assert.Contains(t, note, "with "+p+" unchanged")
		assert.Contains(t, note, `"code --wait", "gvim -f" or "subl -w"`)
		note, err = e.Finish(time.Minute)
		require.NoError(t, err)
		assert.Empty(t, note, "a note for an editor that ran a while")
	})
	t.Run("a new file", func(t *testing.T) {
		e, p := start(t, "")
		require.True(t, e.Created)
		got, err := os.ReadFile(p)
		require.NoError(t, err, "the file isn't there for the editor")
		assert.Equal(t, original, string(got))
		if runtime.GOOS != "windows" {
			info, err := os.Stat(p)
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
		}
		require.NoError(t, os.WriteFile(p, []byte(edited), 0o600))
		_, err = e.Finish(time.Minute)
		require.NoError(t, err)
	})
	t.Run("removed", func(t *testing.T) {
		e, p := start(t, original)
		require.NoError(t, os.Remove(p))
		_, err := e.Finish(time.Minute)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "is gone after the edit")
	})
}

// TestConfigEdit_KeepsAnUnchangedCopyAfterAQuickReturn pins #2709 review
// round 7, 1 for a private copy. A copy still unchanged when the editor
// returns within quickReturn may be one you haven't saved yet. So it is
// kept, and the error says so, names it, and says how to have the editor
// wait. After an editor that ran a while, an unchanged copy is removed.
func TestConfigEdit_KeepsAnUnchangedCopyAfterAQuickReturn(t *testing.T) {
	const original = "aws:\n  region: us-west-2\n"
	isolate(t)
	editCopiesIn(t, t.TempDir())
	t.Cleanup(UnpinConfigFile)
	p := filepath.Join(sharedTestDir(t), "edited.yaml")
	require.NoError(t, os.WriteFile(p, []byte(original), 0o600))
	e, err := StartConfigEdit(p, "")
	require.NoError(t, err)
	require.True(t, e.Private, "the editor edits a file in a directory others can change")

	_, err = e.Finish(100 * time.Millisecond)
	require.Error(t, err)
	for _, want := range []string{"it may have returned before you saved",
		`"code --wait", "gvim -f" or "subl -w"`, "The copy is kept at " + e.Edited} {
		assert.Contains(t, err.Error(), want)
	}
	kept, rerr := os.ReadFile(e.Edited)
	require.NoError(t, rerr, "the copy was thrown away")
	assert.Equal(t, original, string(kept))

	note, err := e.Finish(time.Minute)
	require.NoError(t, err)
	assert.Empty(t, note)
	_, err = os.Stat(filepath.Dir(e.Edited))
	assert.ErrorIs(t, err, os.ErrNotExist)
}
