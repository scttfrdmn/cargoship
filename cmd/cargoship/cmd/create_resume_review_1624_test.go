package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestCreateUpload_ResumeUsageErrors pins the #1624 review's second round for
// what `create upload --resume` refuses before any request: an --upload-id
// that can't name a resume state (#921's rule) was an exit-1 error once the
// bucket had been reached, and security.require_encryption with
// storage.sse_encryption false was checked only after the resume took its
// key, even with --kms-key-id passed. Two source directories are refused
// too (#1017).
func TestCreateUpload_ResumeUsageErrors(t *testing.T) {
	const key = "arn:aws:kms:us-east-1:123456789012:key/a"
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test 1624\n"), 0o600))
	for _, tc := range []struct {
		name, config string
		args         []string
		want         string
	}{
		{"an --upload-id with a path in it", "", []string{"--resume", "--upload-id", "../20261206-x"}, "--upload-id"},
		{"require_encryption with SSE off, and a key", "security:\n  require_encryption: true\nstorage:\n  sse_encryption: false\n",
			[]string{"--resume", "--upload-id", "20261206-x", "--kms-key-id", key}, "sse_encryption"},
		{"two source directories", "", []string{t.TempDir(), "--resume"}, "exactly one SOURCE_DIR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := configHome(t, tc.config) // a fake S3 endpoint, so nothing reaches AWS
			out, err := runRootAll(t, append([]string{"create", "upload", src, "--bucket", "b", "--quiet"}, tc.args...)...)
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, tc.want)
			assert.Empty(t, fake.seen(), "refused before any request")
		})
	}
}

// TestResumeEncryption_AKeyFromTheConfigFile pins the #1624 review's 16th
// item: a refusal of a key storage.kms_key_id gave said to resume without
// --kms-key-id, which leaves the config file's key in place. It names the
// flag value that overrides it.
func TestResumeEncryption_AKeyFromTheConfigFile(t *testing.T) {
	const key, other = "arn:aws:kms:us-east-1:1:key/k", "arn:aws:kms:us-east-1:1:key/o"
	_, _, err := resumeEncryption(&resume.UploadState{UploadID: "u", KMSKeyID: key}, encryptionFlags{kmsKeyID: other})
	require.Error(t, err)
	assert.Equal(t, ExitUsage, ExitCode(err))
	assert.ErrorContains(t, err, "storage.kms_key_id "+other)
	assert.ErrorContains(t, err, "--kms-key-id "+key+", which overrides the config file")
	assert.NotContains(t, err.Error(), "without --kms-key-id")

	_, _, err = resumeEncryption(&resume.UploadState{UploadID: "u"}, encryptionFlags{kmsKeyID: other})
	require.Error(t, err)
	assert.Equal(t, ExitUsage, ExitCode(err))
	assert.ErrorContains(t, err, `--kms-key-id "", which overrides the config file`)

	k, _, err := resumeEncryption(&resume.UploadState{UploadID: "u"}, encryptionFlags{keySet: true})
	require.NoError(t, err, `--kms-key-id "" resumes an upload started without a key`)
	assert.Empty(t, k)
	k, _, err = resumeEncryption(&resume.UploadState{UploadID: "u", KMSKeyID: key}, encryptionFlags{kmsKeyID: key, keySet: true})
	require.NoError(t, err)
	assert.Equal(t, key, k)
}

// TestResumeEncryption_AnotherKeyFlagWithAThirdInTheConfigFile pins the #1624
// review's third round, item 9: a --kms-key-id other than the upload's key was
// told to resume without --kms-key-id to take the upload's, which takes
// storage.kms_key_id's instead. That advice stays only where it holds.
func TestResumeEncryption_AnotherKeyFlagWithAThirdInTheConfigFile(t *testing.T) {
	const key, other, third = "arn:aws:kms:us-east-1:1:key/k", "arn:aws:kms:us-east-1:1:key/o", "arn:aws:kms:us-east-1:1:key/t"
	for _, tc := range []struct {
		name, configKey string
		take            bool
	}{
		{"no key in the config file", "", true},
		{"the upload's key in the config file", key, true},
		{"a third key in the config file", third, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := resumeEncryption(&resume.UploadState{UploadID: "u", KMSKeyID: key},
				encryptionFlags{kmsKeyID: other, keySet: true, configKeyID: tc.configKey})
			require.Error(t, err)
			assert.Equal(t, ExitUsage, ExitCode(err))
			assert.ErrorContains(t, err, "--kms-key-id "+key)
			assert.ErrorContains(t, err, "--force-restart")
			if tc.take {
				assert.ErrorContains(t, err, "or without --kms-key-id to take it")
			} else {
				assert.NotContains(t, err.Error(), "without --kms-key-id", "that takes storage.kms_key_id's key")
			}
		})
	}
}

// TestValidateUploadID pins the rule an upload ID must meet to name a resume
// state (#921), exported for the commands that take one (#1624 review).
func TestValidateUploadID(t *testing.T) {
	for _, id := range []string{"", ".", "..", "a/b", `a\b`, "a..b"} {
		err := resume.ValidateUploadID(id)
		require.Error(t, err, "%q", id)
		assert.ErrorIs(t, err, resume.ErrInvalidUploadID)
	}
	assert.NoError(t, resume.ValidateUploadID("20261206-0123456789abcdef"))
}
