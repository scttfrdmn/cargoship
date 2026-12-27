package encryption

import "testing"

// TestIsAWSManagedS3Key pins the one test of whether a KMS key name is the
// AWS managed key aws/s3, which balance (#2641) and the fleet config's
// widening check (#2884) share.
func TestIsAWSManagedS3Key(t *testing.T) {
	for _, tc := range []struct {
		key  string
		want bool
	}{
		{"alias/aws/s3", true},
		{"arn:aws:kms:us-west-2:111122223333:alias/aws/s3", true},
		{"arn:aws-cn:kms:cn-north-1:111122223333:alias/aws/s3", true},
		{"", false},
		{"alias/fleet", false},
		{"alias/aws/s3-archive", false},
		{"alias/aws/ebs", false},
		{"arn:aws:kms:us-west-2:111122223333:alias/fleet/aws/s3", false},
		{"arn:aws:kms:us-west-2:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab", false},
		{"1234abcd-12ab-34cd-56ef-1234567890ab", false},
	} {
		if got := IsAWSManagedS3Key(tc.key); got != tc.want {
			t.Errorf("IsAWSManagedS3Key(%q) = %v, want %v", tc.key, got, tc.want)
		}
	}
}
