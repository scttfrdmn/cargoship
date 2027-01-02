package cmd

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// requireEncryptionConfig sets security.require_encryption with no KMS key.
const requireEncryptionConfig = "security:\n  require_encryption: true\n"

// TestWriters_RequireEncryptionWithoutAKey pins #1459: security.require_encryption
// was enforced only by upload and sync. create upload, migrate and resume wrote
// data under the bucket's default encryption and exited 0. Each must refuse to
// run without a KMS key, exit 2, before any AWS call: the endpoint here is
// dead, so a command that got past the check fails differently.
func TestWriters_RequireEncryptionWithoutAKey(t *testing.T) {
	for _, tc := range []struct {
		name    string
		command string
		args    func(t *testing.T) []string
	}{
		{"create upload", "create upload", func(t *testing.T) []string {
			return []string{"create", "upload", t.TempDir(), "--bucket", "b", "--quiet", "--ignore-budget"}
		}},
		{"migrate", "migrate", func(t *testing.T) []string {
			return []string{"migrate", "s3://b/legacy/a.tar.zst", "s3://b/mig", "--quiet", "--ignore-budget"}
		}},
		{"resume", "resume", func(t *testing.T) []string {
			return []string{"resume", saveUnencryptedState(t)}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := unparseableConfigHome(t, requireEncryptionConfig)
			out, err := runRoot(t, tc.args(t)...)
			require.Error(t, err, "%s must refuse to run without a KMS key: %s", tc.name, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%s: %v", tc.name, err)
			assert.Contains(t, err.Error(), "security.require_encryption")
			assert.Contains(t, err.Error(), path)
		})
	}
}

// saveUnencryptedState saves the state of an interrupted upload started
// without a KMS key, and returns its upload ID.
func saveUnencryptedState(t *testing.T) string {
	t.Helper()
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test resume\n"), 0o600))
	st := &resume.UploadState{
		UploadID: "20261203-plain", SourceDir: src, Bucket: "b", Prefix: "p", Region: "us-east-1",
		StorageClass: "STANDARD", StartTime: time.Now(), TotalFiles: 1, TotalBytes: 22,
		Settings: &resume.UploadSettings{},
	}
	require.NoError(t, resume.SaveState(st))
	return st.UploadID
}

// TestResume_RequireEncryption: with security.require_encryption set, resume
// refuses an upload started without a key and says how to start it again,
// and lets through one started with a key, whose saved key it keeps (#1459).
func TestResume_RequireEncryption(t *testing.T) {
	unparseableConfigHome(t, requireEncryptionConfig)

	_, err := runRoot(t, "resume", saveUnencryptedState(t))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "was started without a KMS key")
	assert.Contains(t, err.Error(), "--kms-key-id KEY --force-restart")

	st := &resume.UploadState{
		UploadID: "20261203-keyed", SourceDir: t.TempDir(), Bucket: "b", Prefix: "p", Region: "us-east-1",
		KMSKeyID: "alias/lab", StartTime: time.Now(), TotalFiles: 1, TotalBytes: 22,
		Settings: &resume.UploadSettings{},
	}
	require.NoError(t, resume.SaveState(st))
	_, err = runRoot(t, "resume", st.UploadID, "--ignore-budget")
	require.Error(t, err, "the endpoint is dead, so the resume itself fails")
	assert.NotEqual(t, ExitUsage, ExitCode(err), "an upload started with a key satisfies require_encryption: %v", err)
	assert.NotContains(t, err.Error(), "require_encryption")
}
