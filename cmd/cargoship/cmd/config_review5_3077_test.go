package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConfigValidate_AStrayIsRefusedOnlyWhenItDiffers_3077 pins #3077's
// fifth review through config --validate: a stray safeguard key that sets
// nothing other than what is read (its default, a value of spaces, a
// mapping of nulls, storage_class: STANDARD) passes, exit 0, naming the
// key; one that differs is refused, exit 2.
func TestConfigValidate_AStrayIsRefusedOnlyWhenItDiffers_3077(t *testing.T) {
	const aws = "aws:\n  region: us-east-1\n"
	for _, tc := range []struct{ name, text, key string }{
		{"require_encryption at its default", aws + "  require_encryption: false\n", "aws.require_encryption"},
		{"sse_encryption at its default", aws + "  sse_encryption: true\n", "aws.sse_encryption"},
		{"a KMS key of spaces", aws + "  kms_key_id: \" \"\n", "aws.kms_key_id"},
		{"a pricing of nulls", aws + "  pricing:\n    discounts: ~\n", "aws.pricing"},
		{"the value read", "security:\n  require_encryption: true\n" + aws + "  require_encryption: true\n",
			"aws.require_encryption"},
		{"storage_class: STANDARD", aws + "storage:\n  storage_class: STANDARD\n", "storage.storage_class"},
	} {
		t.Run("passes "+tc.name, func(t *testing.T) {
			configHome(t, tc.text)
			out, err := runRootAll(t, "config", "--validate")
			require.NoError(t, err, "config --validate refused a stray that sets nothing other than what is read:\n%s", out)
			assert.Contains(t, out, tc.key)
		})
	}
	for _, tc := range []struct{ name, text, want string }{
		{"the default, beside another value set", "security:\n  require_encryption: true\n" + aws +
			"  require_encryption: false\n", "aws.require_encryption (line 5) is false, but security.require_encryption"},
		{"a pricing with one leaf set", aws + "  pricing:\n    discounts:\n      - {name: EDP, percent: 5}\n" +
			"    price_overrides: ~\n", "aws.pricing (line 3) is a key of cost_control, not aws"},
		{"storage_class: deep-archive", aws + "storage:\n  storage_class: deep-archive\n",
			"rename it default_storage_class: DEEP_ARCHIVE"},
	} {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			configHome(t, tc.text)
			out, err := runRootAll(t, "config", "--validate")
			require.Error(t, err, "config --validate passed a stray that differs from what is read:\n%s", out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error()+out, tc.want)
		})
	}
}
