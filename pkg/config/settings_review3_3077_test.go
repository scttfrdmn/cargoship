package config

import "testing"

// TestReadFileSettings_AStrayAgainstTheValueReadIsRefused_3077 pins #3077's
// third review, 1: a stray safeguard key was exempt whenever the section it
// is for could reach the block holding it, though that section read another
// value. Round 3 refused it when the values differ, and warned of a null or
// empty one (review 2). Since #3171 each is refused as a key CargoShip
// doesn't read, whatever its value, in place and brought in alike.
func TestReadFileSettings_AStrayAgainstTheValueReadIsRefused_3077(t *testing.T) {
	for _, tc := range []struct{ name, text, key string }{
		{"a merge list's first block wins", "x: &x\n  require_encryption: false\ny: &y\n  require_encryption: true\n" +
			"aws:\n  <<: *y\nsecurity:\n  <<: [*x, *y]\n", "aws.require_encryption"},
		{"a block that writes over the shared one", "b: &b\n  require_encryption: true\nm: &m\n  <<: *b\n" +
			"  require_encryption: false\nsecurity:\n  <<: *m\naws:\n  <<: *b\n", "aws.require_encryption"},
		{"in a mapping security merges, written over", "aws: &a\n  region: us-east-1\n  require_encryption: true\n" +
			"security:\n  <<: *a\n  require_encryption: false\n", "aws.require_encryption"},
		{"a defaults block cost_control writes over", "common: &c\n  budget_store_location: /shared.json\n" +
			"  require_encryption: true\ncost_control:\n  <<: *c\n  budget_store_location: /real.json\nsecurity:\n  <<: *c\n",
			"security.budget_store_location"},
		{"a null KMS key in aws", "storage:\n  kms_key_id: alias/x\naws:\n  kms_key_id: ~\n", "aws.kms_key_id"},
		{"an empty require_encryption in aws", "security:\n  require_encryption: true\naws:\n  require_encryption: \"\"\n",
			"aws.require_encryption"},
		{"a bare key in aws", "security:\n  require_encryption: true\naws:\n  require_encryption:\n", "aws.require_encryption"},
		{"an empty pricing in upload", "cost_control:\n  pricing:\n    discounts:\n      - {name: EDP, percent: 5}\n" +
			"upload:\n  pricing: {}\n", "upload.pricing"},
		{"a null merged in", "d: &d\n  region: us-east-1\n  require_encryption: null\nsecurity:\n  require_encryption: true\n" +
			"aws:\n  <<: *d\n", "aws.require_encryption"},
	} {
		t.Run(tc.name, func(t *testing.T) { assertFileRefusesKeys(t, tc.text, tc.key) })
	}
}
