package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConfigValidate_PassesANullOrEmptyStray_3077 pins #3077's fourth
// review: a stray safeguard key that is null or empty sets nothing, so
// config --validate passes the file, exit 0, and names the key as one with
// no effect, on every path: where its section doesn't set it, brought in,
// and under security. Round 3 refused each, though v0.56.0 ran them.
func TestConfigValidate_PassesANullOrEmptyStray_3077(t *testing.T) {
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
			configHome(t, tc.text)
			out, err := runRootAll(t, "config", "--validate")
			require.NoError(t, err, "config --validate refused a stray that sets nothing:\n%s", out)
			assert.Contains(t, out, tc.key)
		})
	}
}
