package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// validateRefusesKey runs config --validate on text and asserts it refuses,
// exit 2, naming key and its line.
func validateRefusesKey(t *testing.T, text, key string) {
	t.Helper()
	configHome(t, text)
	out, err := runRootAll(t, "config", "--validate")
	require.Error(t, err, "config --validate passed %s:\n%s", key, out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), key+" (line", "%v", err)
}

// TestConfigValidate_RefusesANullOrEmptyStray_3077 pins #3077's fourth
// review as #3171 left it: a stray safeguard key that is null or empty sets
// nothing, and config --validate passed the file, exit 0, naming it as a
// key with no effect. Since #3171 it is refused, exit 2, on every path:
// where its section doesn't set it, brought in, and under security. A key
// CargoShip doesn't read is refused whatever its value.
func TestConfigValidate_RefusesANullOrEmptyStray_3077(t *testing.T) {
	for _, tc := range []struct{ name, text, key string }{
		{"a null KMS key in aws", "aws:\n  region: us-east-1\n  kms_key_id: ~\n", "aws.kms_key_id"},
		{"a null merged into aws", "d: &d\n  region: us-east-1\n  require_encryption: null\naws:\n  <<: *d\n",
			"aws.require_encryption"},
		{"a null KMS key in security", "aws:\n  region: us-east-1\nstorage:\n  kms_key_id: alias/x\nsecurity:\n" +
			"  kms_key_id: ~\n", "security.kms_key_id"},
		{"a null merged into security", "aws:\n  region: us-east-1\nd: &d\n  budget_store_location: ~\n" +
			"  require_encryption: true\nsecurity:\n  <<: *d\n", "security.budget_store_location"},
		{"an empty KMS key in security", "aws:\n  region: us-east-1\nsecurity:\n  kms_key_id: \"\"\n", "security.kms_key_id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			validateRefusesKey(t, tc.text, tc.key)
		})
	}
}
