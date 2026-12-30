package config

import (
	"errors"
	"strings"
	"testing"
)

// TestReadFileSettings_AStrayAgainstTheValueReadIsRefused_3077 pins #3077's
// third review, 1: a stray safeguard key was exempt from round 2's refusal
// whenever the section it is for could reach the block holding it, though
// that section read another value, from another block or written over it.
// So security: {<<: [*x, *y]} read x's false while aws: {<<: *y} said true,
// and the file passed with a warning. The stray is now compared with the
// value its section reads, wherever that comes from, and refused when they
// differ, in place and brought in alike.
func TestReadFileSettings_AStrayAgainstTheValueReadIsRefused_3077(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"a merge list's first block wins", "x: &x\n  require_encryption: false\ny: &y\n  require_encryption: true\n" +
			"aws:\n  <<: *y\nsecurity:\n  <<: [*x, *y]\n",
			"aws.require_encryption (line 4, through the alias at line 6) is true, but security.require_encryption " +
				"(line 2, through the alias at line 8), the one read, is false: set security.require_encryption as you " +
				"mean it, and remove aws.require_encryption from the anchor"},
		{"a block that writes over the shared one", "b: &b\n  require_encryption: true\nm: &m\n  <<: *b\n" +
			"  require_encryption: false\nsecurity:\n  <<: *m\naws:\n  <<: *b\n",
			"aws.require_encryption (line 2, through the alias at line 9) is true, but security.require_encryption " +
				"(line 5, through the alias at line 7), the one read, is false: set security.require_encryption as you " +
				"mean it, and remove aws.require_encryption from the anchor"},
		// Round 2 warned of these two, as defaults their section writes over.
		{"in a mapping security merges, written over", "aws: &a\n  region: us-east-1\n  require_encryption: true\n" +
			"security:\n  <<: *a\n  require_encryption: false\n",
			"aws.require_encryption (line 3) is true, but security.require_encryption (line 6), the one read, is " +
				"false: set security.require_encryption as you mean it, and remove aws.require_encryption"},
		{"a defaults block cost_control writes over", "common: &c\n  budget_store_location: /shared.json\n" +
			"  require_encryption: true\ncost_control:\n  <<: *c\n  budget_store_location: /real.json\nsecurity:\n  <<: *c\n",
			"security.budget_store_location (line 2, through the alias at line 8) is /shared.json, but " +
				"cost_control.budget_store_location (line 6), the one read, is /real.json: set " +
				"cost_control.budget_store_location as you mean it, and remove security.budget_store_location from the anchor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeSettingsFile(t, tc.text)
			s, err := ReadFileSettings(path)
			if err == nil {
				t.Fatalf("ReadFileSettings took a stray safeguard against the value read (MergedIn %v):\n%s", s.MergedIn, tc.text)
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

// TestReadFileSettings_ANullOrEmptyStrayIsWarnedOf_3077 pins #3077's third
// review, 2: round 2 refused a stray safeguard key that is null or empty
// beside its section's value, as a value of its own, though a null or an
// empty value is unset everywhere else (round 6's isSet) and v0.56.0 ran
// these files. It is warned of, as before round 2.
func TestReadFileSettings_ANullOrEmptyStrayIsWarnedOf_3077(t *testing.T) {
	for _, tc := range []struct{ name, text string }{
		{"a null KMS key in aws", "storage:\n  kms_key_id: alias/x\naws:\n  kms_key_id: ~\n"},
		{"an empty require_encryption in aws", "security:\n  require_encryption: true\naws:\n  require_encryption: \"\"\n"},
		{"a bare key in aws", "security:\n  require_encryption: true\naws:\n  require_encryption:\n"},
		{"an empty pricing in upload", "cost_control:\n  pricing:\n    discounts:\n      - {name: EDP, percent: 5}\n" +
			"upload:\n  pricing: {}\n"},
		{"a null merged in", "d: &d\n  region: us-east-1\n  require_encryption: null\nsecurity:\n  require_encryption: true\n" +
			"aws:\n  <<: *d\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeSettingsFile(t, tc.text)
			if _, err := ReadFileSettings(path); err != nil {
				t.Fatalf("ReadFileSettings = %v, want a null or empty stray safeguard warned of", err)
			}
			if err := CheckConfigFile(path); err != nil {
				t.Fatalf("CheckConfigFile = %v, want nil", err)
			}
		})
	}
}
