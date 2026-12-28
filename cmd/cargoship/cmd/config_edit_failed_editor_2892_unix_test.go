//go:build unix

package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/config"
)

// TestConfigEdit_AFailedEditorLeavesNoUneditedExample pins #2892 review
// round 8: with no config file, config --edit created the example, and an
// editor that then failed (a shell-form one not installed, as code --wait
// with no code, where sh exits 127; one that exits non-zero; one that can't
// start) exited 1 and left the unedited example for every later command to
// read. The example it created, still as it wrote it, is removed now, and a
// line on stderr says so. A file the editor changed, or one that was there
// before, is kept.
func TestConfigEdit_AFailedEditorLeavesNoUneditedExample(t *testing.T) {
	for _, tc := range []struct {
		name string
		// editor is EDITOR, with {dir} for the directory that holds the
		// scripts; PATH is that directory alone.
		editor string
		// existing is whether a config file holding the example was there
		// before.
		existing bool
		// kept is whether the file is to be there afterwards, holding want.
		kept bool
		want string
	}{
		{name: "a shell-form editor not installed (code --wait), sh exits 127", editor: "code --wait"},
		{name: "an editor that exits 1, the file untouched", editor: "{dir}/fails"},
		{name: "an editor with arguments that exits 1, the file untouched", editor: "{dir}/fails -f"},
		{name: "an editor that can't start", editor: "{dir}/not-a-program"},
		{name: "an editor that edits the file, then exits 1", editor: "{dir}/edits-then-fails", kept: true,
			want: "# my edit\n"},
		{name: "a config file there before, holding the example", editor: "{dir}/fails", existing: true, kept: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := isolatedHome(t)
			target := filepath.Join(home, ".cargoship.yaml")
			if tc.existing {
				require.NoError(t, os.WriteFile(target, []byte(config.GenerateExampleConfig()), 0o600))
			}
			dir := wordSafeDir(t)
			for name, body := range map[string]string{
				"fails":            "#!/bin/sh\nexit 1\n",
				"edits-then-fails": "#!/bin/sh\nprintf '# my edit\\n' >> \"$1\"\nexit 1\n",
				"not-a-program":    "this is not a program\n",
			} {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755))
			}
			t.Setenv("PATH", dir)
			t.Setenv("VISUAL", "")
			t.Setenv("EDITOR", strings.ReplaceAll(tc.editor, "{dir}", dir))

			out, err := runRootAll(t, "config", "--edit")
			require.Error(t, err, out)
			assert.Contains(t, err.Error(), "editor failed")
			if !tc.kept {
				assert.NoFileExists(t, target, "a failed editor left the unedited example:\n%s", out)
				assert.Contains(t, out, "removed "+target+", the example config it created, unchanged, as the editor failed")
				return
			}
			data, rerr := os.ReadFile(target)
			require.NoError(t, rerr, "a failed editor's file was removed:\n%s", out)
			assert.True(t, strings.HasPrefix(string(data), config.GenerateExampleConfig()), "%q", data)
			assert.True(t, strings.HasSuffix(string(data), tc.want), "%q", data)
			assert.NotContains(t, out, "the example config it created")
		})
	}
}
