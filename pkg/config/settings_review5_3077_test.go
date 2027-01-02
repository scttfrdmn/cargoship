package config

import "testing"

// TestReadFileSettings_AStrayIsRefusedWhateverItHolds_3077 pins #3077's
// fifth review, which refused a safeguard key in another section only when
// the value it would set differed from the value read, and warned of one at
// the default, of spaces, of nulls, or the old guide's storage_class:
// STANDARD. Since #3171 each is refused as a key CargoShip doesn't read.
func TestReadFileSettings_AStrayIsRefusedWhateverItHolds_3077(t *testing.T) {
	for _, tc := range []struct{ name, text, key string }{
		{"require_encryption at its default", "aws:\n  require_encryption: false\n", "aws.require_encryption"},
		{"sse_encryption at its default", "aws:\n  sse_encryption: true\n", "aws.sse_encryption"},
		{"require_live_pricing at its default, merged in", "d: &d\n  region: us-east-1\n  require_live_pricing: no\n" +
			"aws:\n  <<: *d\n", "aws.require_live_pricing"},
		{"a KMS key of spaces in aws", "aws:\n  kms_key_id: \"  \"\n", "aws.kms_key_id"},
		{"a KMS key of spaces in security", "storage:\n  kms_key_id: alias/x\nsecurity:\n  kms_key_id: ' '\n",
			"security.kms_key_id"},
		{"a pricing of nulls", "aws:\n  pricing:\n    discounts: ~\n", "aws.pricing"},
		{"the value read, set in its section", "security:\n  require_encryption: true\naws:\n  require_encryption: yes\n",
			"aws.require_encryption"},
		{"the value read, written in storage", "security:\n  require_encryption: true\nstorage:\n  require_encryption: true\n",
			"storage.require_encryption"},
		{"the pricing read, with a null leaf more", "cost_control:\n  pricing:\n    discounts:\n      - {name: EDP, percent: 5}\n" +
			"upload:\n  pricing:\n    Discounts:\n      - {name: EDP, percent: 5}\n    price_overrides: ~\n", "upload.pricing"},
		{"storage_class: STANDARD", "storage:\n  storage_class: STANDARD\n", "storage.storage_class"},
		{"a null storage_class", "storage:\n  storage_class: ~\n", "storage.storage_class"},
		{"storage_class naming default_storage_class's", "storage:\n  storage_class: glacier-ir\n" +
			"  default_storage_class: GLACIER_IR\n", "storage.storage_class"},
		{"a pricing with one leaf set", "aws:\n  pricing:\n    discounts:\n      - {name: EDP, percent: 5}\n    price_overrides: ~\n",
			"aws.pricing"},
		{"a pricing with one leaf that differs", "cost_control:\n  pricing:\n    discounts:\n      - {name: EDP, percent: 5}\n" +
			"upload:\n  pricing:\n    discounts:\n      - {name: EDP, percent: 10}\n    price_overrides: ~\n", "upload.pricing"},
		{"the default, beside another value set", "security:\n  require_encryption: true\naws:\n  require_encryption: false\n",
			"aws.require_encryption"},
		{"sse_encryption off, its section setting none", "aws:\n  sse_encryption: false\n", "aws.sse_encryption"},
		{"another value, written in storage", "security:\n  require_encryption: true\nstorage:\n  require_encryption: false\n",
			"storage.require_encryption"},
		{"storage_class: GLACIER, beside another default_storage_class", "storage:\n  storage_class: GLACIER\n" +
			"  default_storage_class: STANDARD_IA\n", "storage.storage_class"},
	} {
		t.Run(tc.name, func(t *testing.T) { assertFileRefusesKeys(t, tc.text, tc.key) })
	}
}
