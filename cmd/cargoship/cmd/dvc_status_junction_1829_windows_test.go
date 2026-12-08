package cmd

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestDVCStatus_AJunctionIsntMissing pins #1829 review round 2 on Windows,
// where Lstat gives a junction ModeIrregular without ModeDir since Go 1.23.
// A junction needs no privilege to make, as a symbolic link does.
//
// On a file's path, the open follows it no more than a symbolic link, and
// dvc status took it for a file where a directory would be, so the file was
// reported "missing", with no warning. The file is there, behind the
// junction: it is "cannot compare (unreadable)", and the warning says why.
//
// As the file, it is a reparse point that isn't a symbolic link or a
// directory to Lstat, so it gets a warning of its own, with the open's
// reason (round 2's W5: nothing reached that warning).
func TestDVCStatus_AJunctionIsntMissing(t *testing.T) {
	content := "cargoship-test 1829: behind a junction\n"
	for _, tc := range []struct {
		name   string
		rel    string // the file below the checkout
		link   string // the junction, below the checkout
		want   string
		starts string // the warning
	}{
		{"on its path", `data\f.txt`, "data", statusUnreadable,
			`warning: dvc status: data\f.txt wasn't compared: data on its path is a junction, mount point or other ` +
				`reparse point, and dvc status follows no link`},
		{"as the file", `data\f.txt`, `data\f.txt`, statusNotRegular,
			`warning: dvc status: data\f.txt wasn't compared: `},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, outside := t.TempDir(), t.TempDir()
			target := filepath.Join(outside, "f.txt")
			require.NoError(t, os.WriteFile(target, []byte(content), 0o600))
			hash, err := manifest.ComputeContentHash(target)
			require.NoError(t, err)

			junction := filepath.Join(root, tc.link)
			require.NoError(t, os.MkdirAll(filepath.Dir(junction), 0o700))
			out, err := exec.Command("cmd", "/c", "mklink", "/J", junction, outside).CombinedOutput()
			require.NoError(t, err, "mklink /J: %s", out)
			fi, err := os.Lstat(junction)
			require.NoError(t, err)
			t.Logf("Lstat's mode for the junction: %v", fi.Mode())

			var said bytes.Buffer
			assert.Equal(t, tc.want, computeFileStatus(&said, root, filepath.Join(root, tc.rel), hash))
			assert.True(t, strings.HasPrefix(said.String(), tc.starts), "the warning:\n%s", said.String())
			assert.Equal(t, 1, strings.Count(said.String(), "\n"), "one line")
		})
	}
}
