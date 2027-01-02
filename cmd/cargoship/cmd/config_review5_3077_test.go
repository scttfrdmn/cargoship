package cmd

import (
	"testing"
)

// TestConfigValidate_RefusesAStrayWhateverItsValue_3077 pins #3077's fifth
// review as #3171 left it. A stray safeguard key that set nothing other than
// what is read (its default, a value of spaces, a mapping of nulls,
// storage_class: STANDARD) passed config --validate, exit 0, naming the
// key, and one that differed was refused, exit 2. Since #3171 each is
// refused, exit 2, as every key CargoShip doesn't read is.
func TestConfigValidate_RefusesAStrayWhateverItsValue_3077(t *testing.T) {
	const aws = "aws:\n  region: us-east-1\n"
	for _, tc := range []struct{ name, text, key string }{
		{"require_encryption at its default", aws + "  require_encryption: false\n", "aws.require_encryption"},
		{"sse_encryption at its default", aws + "  sse_encryption: true\n", "aws.sse_encryption"},
		{"a KMS key of spaces", aws + "  kms_key_id: \" \"\n", "aws.kms_key_id"},
		{"a pricing of nulls", aws + "  pricing:\n    discounts: ~\n", "aws.pricing.discounts"},
		{"the value read", "security:\n  require_encryption: true\n" + aws + "  require_encryption: true\n",
			"aws.require_encryption"},
		{"storage_class: STANDARD", aws + "storage:\n  storage_class: STANDARD\n", "storage.storage_class"},
		{"the default, beside another value set", "security:\n  require_encryption: true\n" + aws +
			"  require_encryption: false\n", "aws.require_encryption"},
		{"a pricing with one leaf set", aws + "  pricing:\n    discounts:\n      - {name: EDP, percent: 5}\n" +
			"    price_overrides: ~\n", "aws.pricing.discounts"},
		{"storage_class: deep-archive", aws + "storage:\n  storage_class: deep-archive\n", "storage.storage_class"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			validateRefusesKey(t, tc.text, tc.key)
		})
	}
}
