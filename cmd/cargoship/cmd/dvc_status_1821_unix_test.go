//go:build unix

package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// content1821 is what the manifest records for data/f.txt, and what a file
// outside the checkout holds too.
const content1821 = "cargoship-test 1821: the uploaded content\n"

// TestDVCStatus_ReadsTheFileAsAnUploadDoes pins #1821: `dvc status` hashed
// each checkout file by path. A FIFO there hung it, and so did a link to a
// device such as /dev/zero, which a git checkout can hold; a link out of the
// checkout was followed and its target compared; and a directory, or a file
// it can't read, was reported missing. It now opens the file as an upload
// opens a source file. #1829: why one can't be compared is said in dvc
// status's words, and not for each file that isn't regular, whose status
// says so; the command sums those up in one line. #1829 review round 2: the
// warning names the file, and a directory on its path, relative to the
// checkout.
func TestDVCStatus_ReadsTheFileAsAnUploadDoes(t *testing.T) {
	hash := contentHash1821(t)
	linkDir := func(t *testing.T, path string) {
		dir := filepath.Dir(path)
		outside := t.TempDir()
		write1821(t, filepath.Join(outside, filepath.Base(path)), content1821)
		require.NoError(t, os.Remove(dir))
		require.NoError(t, os.Symlink(outside, dir))
	}
	for _, tc := range []struct {
		name   string
		rel    string // the file below the checkout, if not data/f.txt
		make   func(t *testing.T, path string)
		want   string
		starts string // the warning, when one is printed
		saying string // in the warning too
	}{
		{"a regular file", "", func(t *testing.T, path string) { write1821(t, path, content1821) }, "unchanged", "", ""},
		{"a FIFO", "", func(t *testing.T, path string) {
			require.NoError(t, unix.Mkfifo(path, 0o600))
			// Unblock an open that waits for a writer, so the test can end.
			t.Cleanup(func() {
				if f, err := os.OpenFile(path, os.O_WRONLY|unix.O_NONBLOCK, 0); err == nil {
					_ = f.Close()
				}
			})
		}, statusNotRegular, "", ""},
		{"a link to /dev/zero", "", func(t *testing.T, path string) {
			require.NoError(t, os.Symlink("/dev/zero", path))
		}, statusNotRegular, "", ""},
		{"a link to a file outside the checkout", "", func(t *testing.T, path string) {
			outside := filepath.Join(t.TempDir(), "outside.txt")
			write1821(t, outside, content1821)
			require.NoError(t, os.Symlink(outside, path))
		}, statusNotRegular, "", ""},
		{"a directory", "", func(t *testing.T, path string) {
			require.NoError(t, os.Mkdir(path, 0o700))
		}, statusNotRegular, "", ""},
		{"a linked directory on its path", "", linkDir, statusUnreadable,
			"warning: dvc status: data/f.txt wasn't compared: data on its path is a symbolic link, and dvc status follows no link", ""},
		{"a linked directory two levels down", "data/sub/f.txt", linkDir, statusUnreadable,
			"warning: dvc status: data/sub/f.txt wasn't compared: data/sub on its path is a symbolic link, and dvc status follows no link", ""},
		{"a dangling link", "", func(t *testing.T, path string) {
			require.NoError(t, os.Symlink(filepath.Join(t.TempDir(), "gone"), path))
		}, statusNotRegular, "", ""},
		{"a file it can't read", "", func(t *testing.T, path string) {
			if os.Geteuid() == 0 {
				t.Skip("root reads a file of mode 0")
			}
			write1821(t, path, content1821)
			require.NoError(t, os.Chmod(path, 0))
		}, statusUnreadable, "warning: dvc status: can't read data/f.txt: ", "permission denied"},
		// #1829 review round 2: an lstat that fails, not for want of the
		// file, isn't "missing".
		{"a directory on its path it can't search", "", func(t *testing.T, path string) {
			if os.Geteuid() == 0 {
				t.Skip("root searches a directory of mode 0600")
			}
			write1821(t, path, content1821)
			dir := filepath.Dir(path)
			require.NoError(t, os.Chmod(dir, 0o600))
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		}, statusUnreadable, "warning: dvc status: can't read data/f.txt: ", "permission denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			rel := tc.rel
			if rel == "" {
				rel = "data/f.txt"
			}
			path := filepath.Join(root, filepath.FromSlash(rel))
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			tc.make(t, path)

			var said bytes.Buffer
			got := make(chan string, 1)
			go func() { got <- computeFileStatus(&said, root, path, hash) }()
			select {
			case status := <-got:
				assert.Equal(t, tc.want, status)
				if tc.starts == "" {
					assert.Empty(t, said.String())
				} else {
					assert.True(t, strings.HasPrefix(said.String(), tc.starts), "the warning:\n%s", said.String())
					assert.Contains(t, said.String(), tc.saying)
					assert.Equal(t, 1, strings.Count(said.String(), "\n"), "one line")
				}
				// #1829: an upload's words, about a scan dvc status doesn't do.
				assert.NotContains(t, said.String(), "TOCTOU")
				assert.NotContains(t, said.String(), "no longer a directory")
			case <-time.After(5 * time.Second):
				t.Fatal("dvc status didn't return: it read a file that never ends, or waited on a FIFO")
			}
		})
	}
}

func contentHash1821(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "f.txt")
	write1821(t, p, content1821)
	h, err := manifest.ComputeContentHash(p)
	require.NoError(t, err)
	return h
}

func write1821(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}
