package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDVCStatus_AFileWhereItsDirectoryWouldBeIsMissing pins #1829: a path
// whose parent is a regular file, where the manifest has a directory, has
// nothing at it, as when the directory is missing. It was reported
// "cannot compare (unreadable)", with the upload's warning that the data on
// its path "is no longer a directory".
func TestDVCStatus_AFileWhereItsDirectoryWouldBeIsMissing(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "data"), []byte("cargoship-test 1829: not a directory\n"), 0o600))

	var said bytes.Buffer
	assert.Equal(t, "missing", computeFileStatus(&said, root, filepath.Join(root, "data", "f.txt"), "anyhash"))
	assert.Empty(t, said.String(), "nothing is at the path, as for a missing directory")

	said.Reset()
	assert.Equal(t, "missing", computeFileStatus(&said, root, filepath.Join(root, "absent", "f.txt"), "anyhash"),
		"the control: a missing directory")
	assert.Empty(t, said.String())
}
