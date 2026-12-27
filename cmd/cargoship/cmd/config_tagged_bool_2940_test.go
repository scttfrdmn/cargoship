package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConfigFile_ATaggedBooleanIsReadAsItsSpelling pins #2940: the docs say
// security.require_encryption: !!bool off is false and !!bool on is true
// (#2664), and the settings read them so, but the config file's viper read
// refused them, so every command stopped with exit 2 before reading the key.
// Now !!bool on is enforced, as require_encryption: on is, and !!bool off
// lets an upload go ahead.
func TestConfigFile_ATaggedBooleanIsReadAsItsSpelling(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test 2940\n"), 0o600))
	upload := []string{"upload", src, "s3://bkt/archives", "--region", "us-east-1", "--quiet"}

	for _, on := range []string{"!!bool on", "!!bool 'yes'", "!!bool Y"} {
		t.Run("require_encryption: "+on, func(t *testing.T) {
			fake := configHome(t, "security:\n  require_encryption: "+on+"\n")
			_, err := runWithConfig(t, upload...)
			require.Error(t, err, "require_encryption: %s must refuse an upload with no KMS key", on)
			assert.Contains(t, err.Error(), "require_encryption")
			assert.Contains(t, err.Error(), "--kms-key-id", "refused for the missing key, not as a file it can't read")
			assert.NotContains(t, err.Error(), "can't be read")
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Empty(t, fake.seen(), "nothing may be sent to S3 before the refusal")
		})
	}

	for _, off := range []string{"!!bool off", "!!bool \"no\"", "!!bool N"} {
		t.Run("require_encryption: "+off, func(t *testing.T) {
			fake := configHome(t, "security:\n  require_encryption: "+off+"\n")
			_, err := runWithConfig(t, upload...)
			if err != nil {
				assert.NotContains(t, err.Error(), "can't be read")
				assert.NotContains(t, err.Error(), "require_encryption")
			}
			assert.NotEmpty(t, fake.seen(), "the upload goes ahead")

			out := captureStdout(t, func() { _, err = runWithConfig(t, "config", "--validate") })
			require.NoError(t, err, "config --validate takes it:\n%s", out)
			assert.Contains(t, out, "Configuration is valid")
		})
	}
}
