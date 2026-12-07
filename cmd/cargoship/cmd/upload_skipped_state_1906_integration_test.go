//go:build integration

package cmd

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

			var out bytes.Buffer
			var err error
			raw := captureStderr(t, func() {
				_ = captureStdout(t, func() {
					u := NewUploadCmd()
					u.SetArgs(args)
					u.SetOut(&out)
					u.SetErr(&out)
					u.SilenceUsage = true
					err = u.Execute()
				})
			})
			require.Error(t, err, out.String())
			assert.ErrorContains(t, err, c.want)
			assert.Equal(t, 1, strings.Count(out.String(), "upload "+bad+" can't be read, so it is skipped"),
				"once, on the command's stderr:\n%s", out.String())
			assert.NotContains(t, raw, bad, "nothing raw on the process's stderr")
		})
	}
}
