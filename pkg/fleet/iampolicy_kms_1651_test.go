package fleet

import (
	"errors"
	"strings"
	"testing"
)

// TestWriterIAMPolicy_KMSKeyARN pins #1651 item 1: --kms-key-arn went into
// the policy's KMS statements as given, so "not-an-arn", a key id or an alias
// ARN made a policy whose KMS grants match no key: every SSE-KMS write the
// writer made was then denied. A key ARN, in any partition, is taken.
func TestWriterIAMPolicy_KMSKeyARN(t *testing.T) {
	for _, tc := range []struct {
		arn  string
		ok   bool
		want string
	}{
		{"arn:aws:kms:us-west-2:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab", true, ""},
		{"arn:aws:kms:us-west-2:111122223333:key/mrk-1234abcd12ab34cd56ef1234567890ab", true, ""},
		{"arn:aws-cn:kms:cn-north-1:111122223333:key/abcd", true, ""},
		{"arn:aws-us-gov:kms:us-gov-west-1:111122223333:key/abcd", true, ""},
		{"arn:aws-iso-b:kms:us-isob-east-1:111122223333:key/abcd", true, ""},
		{"not-an-arn", false, "not a KMS key ARN"},
		{"1234abcd-12ab-34cd-56ef-1234567890ab", false, "not a KMS key ARN"},
		{"alias/my-key", false, "not a KMS key ARN"},
		{"arn:aws:kms:us-west-2:111122223333:alias/my-key", false, "an alias ARN"},
		{"arn:aws:s3:::bucket", false, "not a KMS key ARN"},
		{"arn:aws:kms:us-west-2:1111:key/abcd", false, "not a KMS key ARN"},
		{"arn:aws:kms::111122223333:key/abcd", false, "not a KMS key ARN"},
		{"arn:aws:kms:us-west-2:111122223333:key/", false, "not a KMS key ARN"},
		{"arn:aws:kms:us-west-2:111122223333:key/ab/cd", false, "not a KMS key ARN"},
		{" arn:aws:kms:us-west-2:111122223333:key/abcd", false, "not a KMS key ARN"},
	} {
		t.Run(tc.arn, func(t *testing.T) {
			out, err := WriterIAMPolicy(WriterPolicyOptions{Bucket: "bkt", DataPrefix: "writers/w1", KMSKeyARN: tc.arn})
			if tc.ok {
				if err != nil {
					t.Fatalf("refused the key ARN %q: %v", tc.arn, err)
				}
				if !strings.Contains(out, tc.arn) {
					t.Errorf("the policy doesn't grant %q:\n%s", tc.arn, out)
				}
				return
			}
			if err == nil {
				t.Fatalf("WriterIAMPolicy took --kms-key-arn %q:\n%s", tc.arn, out)
			}
			if !errors.Is(err, ErrInvalidKMSKeyARN) {
				t.Errorf("error %v is not ErrInvalidKMSKeyARN", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q doesn't say %q", err, tc.want)
			}
		})
	}
}
