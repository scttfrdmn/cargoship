//go:build integration

package cmd

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestUploadResume_RefusedWhenTheStatesCantBeRead pins #2385: upload --resume
// whose look for an interrupted upload failed, as on a state directory it
// can't read, warned "Failed to check for interrupted uploads" and started a
// new upload, under a new ID, of every file, and exited 0. The stopped
// upload's objects stayed, named by no manifest. An explicit --resume now
// exits 1 and stores nothing. Without --resume the run still warns, as before.
func TestUploadResume_RefusedWhenTheStatesCantBeRead(t *testing.T) {
	for _, tc := range []struct {
		name   string
		unread func(t *testing.T, dir string)
	}{
		// On any OS: a file where the directory should be can't be listed.
		{name: "a file", unread: func(t *testing.T, dir string) {
			require.NoError(t, os.MkdirAll(filepath.Dir(dir), 0o700))
			require.NoError(t, os.WriteFile(dir, []byte("not a directory"), 0o600))
		}},
		{name: "mode 000", unread: func(t *testing.T, dir string) {
			if runtime.GOOS == "windows" || os.Geteuid() == 0 {
				t.Skip("needs a directory its user can't read")
			}
			require.NoError(t, os.MkdirAll(dir, 0o700))
			require.NoError(t, os.Chmod(dir, 0))
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			dir, err := resume.GetStateDir()
			require.NoError(t, err)
			require.Equal(t, filepath.Join(home, ".cargoship", "state"), dir)
			tc.unread(t, dir)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2385 a\n"})
			const prefix = "resume-detect-2385"

			out, err := e.upload(t, src, prefix, "--resume")
			require.Error(t, err, out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), "--resume: can't look for an interrupted upload of "+src)
			assert.Contains(t, err.Error(), dir)
			assert.Contains(t, err.Error(), "Nothing was uploaded")
			assert.Contains(t, err.Error(), "cargoship resume <upload-id>")
			assert.Contains(t, err.Error(), "cargoship resume clean")
			assert.NotContains(t, out, "Failed to check for interrupted uploads", "a refusal, not a warning")
			assert.Empty(t, e.keys(t, prefix), "a refused --resume stores nothing")

			out, _ = e.upload(t, src, prefix)
			assert.Contains(t, out, "Failed to check for interrupted uploads", "without --resume it warns, as before")
		})
	}
}
