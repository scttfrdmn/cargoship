//go:build integration

package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRestore_RefusesAnEmptyMode pins #3027, item 4: `restore URL out
// --file ""` took the empty value for a path, created out/, matched no file,
// and exited 1, where download refuses an empty selector as a usage error
// (#2891). An empty --hash, --git-commit or --dvc-stage was read as none
// given, so beside another mode it was ignored without a word. Each is a
// usage error now, exit 2, and the output directory isn't created. Each runs
// through the root, as main runs it.
func TestRestore_RefusesAnEmptyMode(t *testing.T) {
	e := newUploadEmulator(t)
	url := e.uploadedURL(t, "restore-3027", "--direct-upload=false")
	tests := []struct {
		args []string
		want string
	}{
		{[]string{"--file", ""}, "--file is empty"},
		{[]string{"--file="}, "--file is empty"},
		{[]string{"--file", "a.txt", "--file", ""}, "--file is empty"},
		{[]string{"--hash", ""}, "--hash is empty"},
		{[]string{"--hash", "", "--file", "a.txt"}, "--hash is empty"},
		{[]string{"--git-commit", "", "--file", "a.txt"}, "--git-commit is empty"},
		{[]string{"--dvc-stage=", "--file", "a.txt"}, "--dvc-stage is empty"},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "out")
			res, err := runRootAll(t, append([]string{"restore", url, out, "--region", testRegion}, tt.args...)...)
			require.Error(t, err, res)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), tt.want)
			_, serr := os.Stat(out)
			assert.True(t, os.IsNotExist(serr), "the output directory must not be created: %v", serr)
		})
	}

	// A path with something in it still restores.
	out := filepath.Join(t.TempDir(), "out")
	res, err := runRootAll(t, "restore", url, out, "--region", testRegion, "--file", "a.txt")
	require.NoError(t, err, res)
	assert.NotEmpty(t, fileUnder(t, out, "a.txt"), res)
}
