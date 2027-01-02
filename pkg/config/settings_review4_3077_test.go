package config

import "testing"

// TestReadFileSettings_AStrayThatSetsNothingIsRefused_3077 pins #3077's
// fourth review, which kept a null or empty stray safeguard key a warning on
// every path, since v0.56.0 ran each file. Since #3171 a key CargoShip
// doesn't read is refused whatever its value, a null or an empty one too.
func TestReadFileSettings_AStrayThatSetsNothingIsRefused_3077(t *testing.T) {
	for _, tc := range []struct{ name, text, key string }{
		{"a null KMS key in aws, storage setting none", "aws:\n  kms_key_id: ~\n", "aws.kms_key_id"},
		{"a null merged into aws, no security", "d: &d\n  region: us-east-1\n  require_encryption: null\naws:\n  <<: *d\n",
			"aws.require_encryption"},
		{"a null KMS key in security, beside storage's", "storage:\n  kms_key_id: alias/x\nsecurity:\n  kms_key_id: ~\n",
			"security.kms_key_id"},
		{"a null merged into security, cost_control setting none", "d: &d\n  budget_store_location: ~\n" +
			"  require_encryption: true\nsecurity:\n  <<: *d\n", "security.budget_store_location"},
		{"an empty KMS key in security", "security:\n  kms_key_id: \"\"\n", "security.kms_key_id"},
	} {
		t.Run(tc.name, func(t *testing.T) { assertFileRefusesKeys(t, tc.text, tc.key) })
	}
}
