//go:build integration

package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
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
		fix    string // the advice, by the cause (#2390 review)
	}{
		// On any OS: a file where the directory should be can't be listed.
		{name: "a file", fix: "is a file, not a directory: move it aside", unread: func(t *testing.T, dir string) {
			require.NoError(t, os.MkdirAll(filepath.Dir(dir), 0o700))
			require.NoError(t, os.WriteFile(dir, []byte("not a directory"), 0o600))
		}},
		{name: "mode 000", fix: "Make the resume state directory %s readable", unread: func(t *testing.T, dir string) {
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
			assert.Contains(t, err.Error(), strings.ReplaceAll(tc.fix, "%s", dir))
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

// TestUploadResume_RefusedWhenAStateFileCantBeRead pins the #2390 review's
// first item, of #2385's kind: a state file that can't be read, corrupt or
// in a directory that can be listed but not searched, was skipped with a
// warning. Then `upload --resume` found no interrupted upload, said it was
// starting a new upload, and exited 0, while the skipped file may be the
// upload to resume. It now exits 1, naming each file, and stores nothing.
// Without --resume the run warns and uploads, as before.
func TestUploadResume_RefusedWhenAStateFileCantBeRead(t *testing.T) {
	const id = "20261214-00000000002390aa"
	for _, tc := range []struct {
		name   string
		unread func(t *testing.T, dir, file string)
	}{
		{name: "a corrupt state", unread: func(t *testing.T, _, file string) {
			require.NoError(t, os.WriteFile(file, []byte(`{"upload_id": "`+id+`", "source_dir":`), 0o600))
		}},
		{name: "a directory it can list but not search", unread: func(t *testing.T, dir, file string) {
			if runtime.GOOS == "windows" || os.Geteuid() == 0 {
				t.Skip("needs a directory its user can't search")
			}
			require.NoError(t, os.WriteFile(file, []byte(`{"upload_id": "`+id+`"}`), 0o600))
			require.NoError(t, os.Chmod(dir, 0o400))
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
			require.NoError(t, os.MkdirAll(dir, 0o700))
			file := filepath.Join(dir, id+resume.StateFileExtension)
			tc.unread(t, dir, file)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2390 a\n"})
			const prefix = "resume-skipped-2390"

			out, err := e.upload(t, src, prefix, "--resume")
			require.Error(t, err, out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), "--resume: no readable resume state of an upload of "+src)
			assert.Contains(t, err.Error(), file, "the refusal names each file")
			assert.Contains(t, err.Error(), "Nothing was uploaded")
			assert.Contains(t, err.Error(), "cargoship resume clean <upload-id>")
			assert.NotContains(t, out, "starting a new upload", "a refusal, not a new upload")
			assert.Empty(t, e.keys(t, prefix), "a refused --resume stores nothing")

			out, _ = e.upload(t, src, prefix)
			assert.Contains(t, out, "the local resume state of upload "+id+" can't be read, so it is skipped",
				"without --resume it warns, as before")
		})
	}
}

// TestUploadResume_ResumesBesideAStateFileThatCantBeRead pins the scope of
// the #2390 review's refusal: a readable state of the upload is resumed, and
// a state file beside it that can't be read is warned of, as before, rather
// than refusing every --resume while such a file is there.
func TestUploadResume_ResumesBesideAStateFileThatCantBeRead(t *testing.T) {
	e := newUploadEmulator(t)
	src := interruptedSource(t)
	prefix := fmt.Sprintf("resume-beside-2390-%d", time.Now().UnixNano())
	id := fmt.Sprintf("20261214-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, src, prefix, id, func(*pipeline.PipelineConfig) {})
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	const corrupt = "20261214-00000000002390bb"
	file := filepath.Join(dir, corrupt+resume.StateFileExtension)
	require.NoError(t, os.WriteFile(file, []byte(`{"upload_id":`), 0o600))
	t.Cleanup(func() { _ = os.Remove(file) })

	out, err := e.upload(t, src, prefix, "--resume")
	require.NoError(t, err, out)
	assert.Contains(t, out, "the local resume state of upload "+corrupt+" can't be read, so it is skipped")
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	assert.Equal(t, id, ms[0].UploadID, "the readable state's upload is resumed")
	assert.Len(t, ms[0].Files, interruptedFiles)
}
