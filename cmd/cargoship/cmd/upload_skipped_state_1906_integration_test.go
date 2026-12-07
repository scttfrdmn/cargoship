//go:build integration

package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestUpload_ACorruptStateWarnsOnceOnTheCommandsStderr pins #1906: an
// upload looked for an interrupted one twice, and each look printed a raw
// "Warning: failed to load state …" line on the process's stderr for a state
// file it couldn't load, outside the command's writer. The upload says it
// once, on its own stderr.
func TestUpload_ACorruptStateWarnsOnceOnTheCommandsStderr(t *testing.T) {
	e := newUploadEmulator(t)
	bad := stateDirWithACorruptState(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "alpha", "b.txt": "bravo"})

	var out string
	var err error
	raw := captureStderr(t, func() {
		_ = captureStdout(t, func() { out, err = e.upload(t, src, "skipped-1906") })
	})
	require.NoError(t, err, out)
	assert.Equal(t, 1, strings.Count(out, "upload "+bad+" can't be read, so it is skipped"),
		"once, on the command's stderr:\n%s", out)
	assert.NotContains(t, raw, bad, "nothing raw on the process's stderr")
}

// TestUpload_ACorruptStateIsWarnedOfBeforeARefusal pins #1936's review, N2:
// the upload warned of a state file it couldn't read at its check for an
// interrupted upload, which a run refused before then never reached. So a
// refusal under security.require_encryption, or a bucket it couldn't reach,
// said nothing of the state, though it may be the upload the run was meant
// to resume. It warns at the run's first look at its states, once.
func TestUpload_ACorruptStateIsWarnedOfBeforeARefusal(t *testing.T) {
	for _, c := range []struct {
		name   string
		config string // the user config file, "" for none
		bucket func(e *uploadEmulator) string
		key    bool // the run passes --kms-key-id
		want   string
	}{
		{"security.require_encryption, no key", "security:\n  require_encryption: true\n",
			func(e *uploadEmulator) string { return e.bucket }, false, "needs a KMS key"},
		{"a bucket that isn't there, with a key", "",
			func(e *uploadEmulator) string { return e.bucket + "-missing" }, true, "is not accessible"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			if c.config != "" {
				encryptionConfigHome(t, c.config)
			} else {
				home := t.TempDir()
				t.Setenv("HOME", home)
				t.Setenv("USERPROFILE", home)
			}
			bad := writeACorruptState(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "alpha"})
			args := []string{src, "s3://" + c.bucket(e) + "/skipped-1906-refused", "--region", testRegion, "--quiet",
				"--ignore-budget"}
			if c.key {
				args = append(args, "--kms-key-id", e.newKey(t))
			}

			// #1936 review round 3, N1: stdout and stderr apart, so a warning
			// on stdout is seen.
			stdout, stderr, rawOut, rawErr, err := runUploadApart(t, args)
			require.Error(t, err, stderr)
			assert.ErrorContains(t, err, c.want)
			assert.Equal(t, 1, strings.Count(stderr, "upload "+bad+" can't be read, so it is skipped"),
				"once, on the command's stderr:\n%s", stderr)
			assert.NotContains(t, stdout, bad, "nothing on the command's stdout")
			assert.NotContains(t, rawOut, bad, "nothing raw on the process's stdout")
			assert.NotContains(t, rawErr, bad, "nothing raw on the process's stderr")
		})
	}
}

// runUploadApart runs `cargoship upload ARGS...` in-process with its stdout
// and stderr apart. It returns what the command wrote to each, what was
// written to the process's stdout and stderr outside them, and its error.
func runUploadApart(t *testing.T, args []string) (stdout, stderr, rawOut, rawErr string, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	rawErr = captureStderr(t, func() {
		rawOut = captureStdout(t, func() {
			u := NewUploadCmd()
			u.SetArgs(args)
			u.SetOut(&out)
			u.SetErr(&errOut)
			u.SilenceUsage = true
			err = u.Execute()
		})
	})
	return out.String(), errOut.String(), rawOut, rawErr, err
}

// TestUpload_AStateDirectoryItCantReadIsWarnedOfOnStderr pins #1936's
// review, round 3 (N1): an upload that can't look for an interrupted one
// says so on the command's stderr. Before #1936 it printed "Failed to check
// for interrupted uploads" on the process's stdout. Here the state directory
// is a file, which can't be listed, on any OS.
func TestUpload_AStateDirectoryItCantReadIsWarnedOfOnStderr(t *testing.T) {
	e := newUploadEmulator(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(dir), 0o700))
	require.NoError(t, os.WriteFile(dir, []byte("not a directory"), 0o600))
	src := writeSourceTree(t, map[string]string{"a.txt": "alpha"})

	stdout, stderr, rawOut, rawErr, err := runUploadApart(t, []string{src, "s3://" + e.bucket + "/statedir-1906",
		"--region", testRegion, "--quiet", "--ignore-budget"})
	t.Logf("upload: %v\nstderr:\n%s", err, stderr)
	const line = "Failed to check for interrupted uploads"
	assert.Equal(t, 1, strings.Count(stderr, "⚠️  Warning: "+line), "once, on the command's stderr:\n%s", stderr)
	assert.NotContains(t, stdout, line, "nothing on the command's stdout")
	assert.NotContains(t, rawOut, line, "nothing raw on the process's stdout")
	assert.NotContains(t, rawErr, line, "nothing raw on the process's stderr")
}
