package encryption

import "testing"

// TestIsKeyARNAndIsKeyName pins the one validator of a KMS key's name that
// pkg/fleet's policy check and pkg/launch's trust_manifest_keys check share
// (#2430 review I2): the two regexes had drifted, and one refused every key
// ARN in the European Sovereign Cloud, whose region's first part has four
// letters.
func TestIsKeyARNAndIsKeyName(t *testing.T) {
	const id = "1234abcd-12ab-34cd-56ef-1234567890ab"
	for _, tc := range []struct {
		s           string
		arn, oneKey bool
	}{
		{"arn:aws:kms:us-east-1:123456789012:key/" + id, true, true},
		{"arn:aws-eusc:kms:eusc-de-east-1:123456789012:key/" + id, true, true},
		{"arn:aws-cn:kms:cn-north-1:123456789012:key/" + id, true, true},
		{"arn:aws-us-gov:kms:us-gov-west-1:123456789012:key/" + id, true, true},
		{"arn:aws-iso-b:kms:us-isob-east-1:123456789012:key/" + id, true, true},
		{"arn:aws:kms:il-central-1:123456789012:key/mrk-1234abcd12ab34cd56ef1234567890ab", true, true},
		{id, false, true},
		{"mrk-1234abcd12ab34cd56ef1234567890ab", false, true},
		// A policy's resource matches any key ID KMS reports; a trusted
		// key must be one KMS could have assigned.
		{"arn:aws:kms:us-east-1:123456789012:key/abcd", true, false},
		{"alias/fleet", false, false},
		{"arn:aws:kms:us-east-1:123456789012:alias/fleet", false, false},
		{"arn:aws:s3:::bucket", false, false},
		{"arn:aws:kms:us-east-1:12345:key/" + id, false, false},
		{"ARN:aws:kms:us-east-1:123456789012:key/" + id, false, false},
		{"1234ABCD-12AB-34CD-56EF-1234567890AB", false, false},
		{" " + id, false, false},
		{"", false, false},
	} {
		if got := IsKeyARN(tc.s); got != tc.arn {
			t.Errorf("IsKeyARN(%q) = %v, want %v", tc.s, got, tc.arn)
		}
		if got := IsKeyName(tc.s); got != tc.oneKey {
			t.Errorf("IsKeyName(%q) = %v, want %v", tc.s, got, tc.oneKey)
		}
	}
}
