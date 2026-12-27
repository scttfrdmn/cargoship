package launch

import (
	"strings"
	"testing"
)

// TestValidateConfig_AWSManagedKey pins #2936: nothing warned of
// s3_config.kms_key_id set to the AWS managed key alias/aws/s3 (or its alias
// ARN) on its own. Every principal in the account may use that key through
// S3, so s3:GetObject alone reads what a writer stores under it: a warning.
// And only S3 may use it, so encrypt_manifest, which seals each manifest
// under the key with a KMS request of the writer's own, fails every cycle:
// an error, which sign-config and the agent refuse.
func TestValidateConfig_AWSManagedKey(t *testing.T) {
	for _, tc := range []struct {
		name     string
		key      string
		sealed   bool
		want     Severity // "" for no issue on s3_config.kms_key_id
		contains []string
	}{
		{"the alias", "alias/aws/s3", false, SeverityWarn, []string{"AWS managed key", "s3:GetObject", "customer managed key"}},
		{"the alias ARN", "arn:aws:kms:us-west-2:111122223333:alias/aws/s3", false, SeverityWarn, []string{"AWS managed key"}},
		{"padded with spaces", " alias/aws/s3 ", false, SeverityWarn, []string{"AWS managed key"}},
		{"with encrypt_manifest", "alias/aws/s3", true, SeverityError, []string{"AWS managed key", "encrypt_manifest", "every cycle"}},
		{"a customer key", "arn:aws:kms:us-west-2:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab", true, "", nil},
		{"a customer alias", "alias/fleet", false, "", nil},
		{"a look-alike customer alias", "alias/aws/s3-archive", false, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := validConfig()
			c.S3Config.KMSKeyID, c.EncryptManifest = tc.key, tc.sealed
			var got []ConfigIssue
			for _, is := range ValidateConfig(c) {
				if is.Field == "s3_config.kms_key_id" {
					got = append(got, is)
				}
			}
			if tc.want == "" {
				if len(got) != 0 {
					t.Fatalf("issues on s3_config.kms_key_id = %v, want none", got)
				}
				return
			}
			if len(got) != 1 {
				t.Fatalf("issues on s3_config.kms_key_id = %v, want one", got)
			}
			if got[0].Severity != tc.want {
				t.Errorf("severity %q, want %q", got[0].Severity, tc.want)
			}
			for _, w := range tc.contains {
				if !strings.Contains(got[0].Message, w) {
					t.Errorf("message %q doesn't say %q", got[0].Message, w)
				}
			}
		})
	}
}
