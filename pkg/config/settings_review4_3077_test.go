package config

import (
	"slices"
	"testing"
)

// TestReadFileSettings_ANullOrEmptyStrayIsWarnedOfOnEveryPath_3077 pins
// #3077's fourth review: round 3 kept a null or empty stray safeguard key a
// warning only where its section sets the key. Where the section doesn't
// (the not-in-effect refusal, in place and brought in), and under
// cost_control, security or storage (the misplaced-key refusal, #3052), a
// key that sets nothing was refused, and v0.56.0 ran each file. Each is
// warned of, as an unread key or a key of another section.
func TestReadFileSettings_ANullOrEmptyStrayIsWarnedOfOnEveryPath_3077(t *testing.T) {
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
		t.Run(tc.name, func(t *testing.T) {
			path := writeSettingsFile(t, tc.text)
			s, err := ReadFileSettings(path)
			if err != nil {
				t.Fatalf("ReadFileSettings = %v, want a stray that sets nothing warned of:\n%s", err, tc.text)
			}
			if !slices.Contains(s.Unread, tc.key) && s.MergedIn[tc.key] == "" {
				t.Errorf("%s isn't warned of: Unread %v, MergedIn %v", tc.key, s.Unread, s.MergedIn)
			}
			if err := CheckConfigFile(path); err != nil {
				t.Fatalf("CheckConfigFile = %v, want nil", err)
			}
		})
	}
}
