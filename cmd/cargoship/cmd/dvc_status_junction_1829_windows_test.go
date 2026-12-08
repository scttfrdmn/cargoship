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

// TestDVCStatus_AJunctionOnItsPathIsntMissing pins #1829 review round 2 on
// Windows: a junction on a file's path, which the open follows no more than
// a symbolic link, had the file reported "missing", with no warning. Since
// Go 1.23, Lstat gives a junction ModeIrregular without ModeDir, which dvc
// status took for a file where a directory would be. The file is there,
// behind the junction, so it is "cannot compare (unreadable)", and the
// warning says why. A junction needs no privilege to make, as a symbolic
// link does.
func TestDVCStatus_AJunctionOnItsPathIsntMissing(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	content := "cargoship-test 1829: behind a junction\n"
	target := filepath.Join(outside, "f.txt")
	require.NoError(t, os.WriteFile(target, []byte(content), 0o600))
	hash, err := manifest.ComputeContentHash(target)
	require.NoError(t, err)

	junction := filepath.Join(root, "data")
	out, err := exec.Command("cmd", "/c", "mklink", "/J", junction, outside).CombinedOutput()
	require.NoError(t, err, "mklink /J: %s", out)
	fi, err := os.Lstat(junction)
	require.NoError(t, err)
	t.Logf("Lstat's mode for the junction: %v", fi.Mode())

	var said bytes.Buffer
	assert.Equal(t, statusUnreadable, computeFileStatus(&said, root, filepath.Join(junction, "f.txt"), hash))
	assert.True(t, strings.HasPrefix(said.String(), `warning: dvc status: data\f.txt wasn't compared: data on its path is `+
		`a junction, mount point or other reparse point, and dvc status follows no link`), "the warning:\n%s", said.String())
	assert.Equal(t, 1, strings.Count(said.String(), "\n"), "one line")
}
