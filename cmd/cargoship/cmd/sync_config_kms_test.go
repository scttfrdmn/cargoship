package cmd

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSyncConfigFileKMSKey pins where #989 (#1195) met #990 (#1192). Each
// gave sync a KMS key: #1195 the config file's storage.kms_key_id, set on the
// pipeline config, and #990 --kms-key-id, applied over it. Merged, the flag's
// empty default overwrote the file's key, so a configured key encrypted
// nothing. security.require_encryption also checked only the file, so it
// refused `sync --kms-key-id K`, and --encrypt-manifest refused a key from
// the file. The file's key is now --kms-key-id's default.
func TestSyncConfigFileKMSKey(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("config kms\n"), 0o600))
	// --force: the stand-in S3 refuses the previous-manifest listing.
	sync := func(extra ...string) (string, error) {
		return runWithConfig(t, append([]string{"sync", src, "s3://bkt/archives", "--region", "us-east-1",
			"--quiet", "--force", "--ignore-budget"}, extra...)...)
	}
	// The object writes: a POST to the bucket itself is a DeleteObjects, the
	// failed run's cleanup (#1563), which stores nothing.
	puts := func(fake *recordingS3) []recordedReq {
		var out []recordedReq
		for _, r := range fake.seen() {
			if r.path == "/bkt" {
				continue
			}
			if r.method == http.MethodPut || r.method == http.MethodPost {
				out = append(out, r)
			}
		}
		return out
	}
	const fileKey = "storage:\n  kms_key_id: alias/from-config\n"

	t.Run("the file's key is the default", func(t *testing.T) {
		fake := configHome(t, fileKey)
		out, _ := sync()
		p := puts(fake)
		require.NotEmpty(t, p, "sync sent no write: %s", out)
		for _, r := range p {
			assert.Equal(t, "alias/from-config", r.kmsKeyID, "%s %s", r.method, r.path)
		}
	})
	t.Run("the flag wins", func(t *testing.T) {
		fake := configHome(t, fileKey)
		_, _ = sync("--kms-key-id", "alias/from-flag")
		p := puts(fake)
		require.NotEmpty(t, p)
		for _, r := range p {
			assert.Equal(t, "alias/from-flag", r.kmsKeyID, "%s %s", r.method, r.path)
		}
	})
	t.Run("require_encryption accepts the flag", func(t *testing.T) {
		fake := configHome(t, "security:\n  require_encryption: true\n")
		_, err := sync("--kms-key-id", "alias/from-flag")
		if err != nil {
			assert.NotContains(t, err.Error(), "require_encryption")
		}
		assert.NotEmpty(t, puts(fake), "a sync with --kms-key-id meets require_encryption")
	})
	t.Run("require_encryption still refuses no key", func(t *testing.T) {
		fake := configHome(t, "security:\n  require_encryption: true\n")
		_, err := sync()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "require_encryption")
		assert.Contains(t, err.Error(), "--kms-key-id")
		assert.Equal(t, ExitUsage, ExitCode(err))
		assert.Empty(t, fake.seen(), "nothing may be sent before the refusal")
	})
	t.Run("--encrypt-manifest takes the file's key", func(t *testing.T) {
		fake := configHome(t, fileKey)
		_, err := sync("--encrypt-manifest")
		if err != nil {
			assert.NotContains(t, err.Error(), "requires --kms-key-id")
		}
		assert.NotEmpty(t, puts(fake), "--encrypt-manifest with storage.kms_key_id must go ahead")
	})
}
