package config

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// TestReadFileSettings_AStrayIsRefusedOnlyWhenItDiffersFromWhatIsRead_3077
// pins #3077's fifth review, one rule for a safeguard key in another section:
// it is refused only when the value it would set, read as its section's
// reader reads it (trimmed, a mapping by the leaves it sets), differs from
// the value that section reads, its own when set, else the default. Rounds
// 2 to 4 judged it by pieces, so a stray at the default, a value of spaces,
// a mapping of nulls, and the old guide's storage_class: STANDARD stopped
// every command, though each sets nothing that isn't in effect and v0.56.0
// ran it. Each is warned of; a stray that differs is still refused.
func TestReadFileSettings_AStrayIsRefusedOnlyWhenItDiffersFromWhatIsRead_3077(t *testing.T) {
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
	} {
		t.Run("warned: "+tc.name, func(t *testing.T) {
			path := writeSettingsFile(t, tc.text)
			s, err := ReadFileSettings(path)
			if err != nil {
				t.Fatalf("ReadFileSettings = %v, want %s warned of, since it sets nothing that isn't read:\n%s", err, tc.key, tc.text)
			}
			// A mapping is named by its leaves (aws.pricing.discounts).
			named := slices.ContainsFunc(s.Unread, func(k string) bool { return k == tc.key || strings.HasPrefix(k, tc.key+".") })
			if !named && s.MergedIn[tc.key] == "" {
				t.Errorf("%s isn't warned of: Unread %v, MergedIn %v", tc.key, s.Unread, s.MergedIn)
			}
			if err := CheckConfigFile(path); err != nil {
				t.Fatalf("CheckConfigFile = %v, want nil", err)
			}
		})
	}
	for _, tc := range []struct{ name, text, want string }{
		{"a pricing with one leaf set", "aws:\n  pricing:\n    discounts:\n      - {name: EDP, percent: 5}\n    price_overrides: ~\n",
			"aws.pricing (line 2) is a key of cost_control, not aws, and cost_control doesn't set it, so it isn't in " +
				"effect: set it under cost_control, or remove it"},
		{"a pricing with one leaf that differs", "cost_control:\n  pricing:\n    discounts:\n      - {name: EDP, percent: 5}\n" +
			"upload:\n  pricing:\n    discounts:\n      - {name: EDP, percent: 10}\n    price_overrides: ~\n",
			"upload.pricing (line 6) differs from cost_control.pricing (line 2), the one read: set cost_control.pricing " +
				"as you mean it, and remove upload.pricing"},
		{"the default, beside another value set", "security:\n  require_encryption: true\naws:\n  require_encryption: false\n",
			"aws.require_encryption (line 4) is false, but security.require_encryption (line 2), the one read, is true: " +
				"set security.require_encryption as you mean it, and remove aws.require_encryption"},
		{"sse_encryption off, its section setting none", "aws:\n  sse_encryption: false\n",
			"aws.sse_encryption (line 2) is a key of storage, not aws, and storage doesn't set it, so it isn't in effect: " +
				"set it under storage, or remove it"},
		{"another value, written in storage", "security:\n  require_encryption: true\nstorage:\n  require_encryption: false\n",
			"storage.require_encryption (line 4) is false, but security.require_encryption (line 2), the one read, is " +
				"true: set security.require_encryption as you mean it, and remove storage.require_encryption"},
		{"storage_class: GLACIER, beside another default_storage_class", "storage:\n  storage_class: GLACIER\n" +
			"  default_storage_class: STANDARD_IA\n",
			"storage.storage_class (line 2) is not a key CargoShip reads: storage.default_storage_class (line 3), " +
				"STANDARD_IA, is the class the writers use, so remove storage_class"},
	} {
		t.Run("refused: "+tc.name, func(t *testing.T) {
			path := writeSettingsFile(t, tc.text)
			s, err := ReadFileSettings(path)
			if err == nil {
				t.Fatalf("ReadFileSettings took a stray that differs from what is read (MergedIn %v):\n%s", s.MergedIn, tc.text)
			}
			if !strings.HasSuffix(err.Error(), tc.want) {
				t.Fatalf("ReadFileSettings = %v, want it to end %q", err, tc.want)
			}
			if err := CheckConfigFile(path); !errors.Is(err, ErrUnreadableConfig) {
				t.Fatalf("CheckConfigFile = %v, want ErrUnreadableConfig", err)
			}
		})
	}
}
