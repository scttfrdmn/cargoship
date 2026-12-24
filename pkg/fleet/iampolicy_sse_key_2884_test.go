package fleet

import (
	"encoding/json"
	"testing"
)

// TestWriterIAMPolicy_PinsTheSSEKey pins #2884's IAM half: a writer policy
// with a fleet key granted s3:PutObject under any SSE-KMS key, so a config
// that moved s3_config.kms_key_id to the AWS managed key aws/s3, which needs
// no grant of its own (its key policy lets every principal in the account use
// it through S3), stored the writer's data where s3:GetObject alone reads
// it. The policy denies a PutObject under a KMS key other than the fleet key
// now. A request under no KMS key (SSE-S3) isn't denied, so the drop a
// signed config may make (drop_encryption) still writes, and nor is a part
// of a multipart upload that S3 gives no key.
func TestWriterIAMPolicy_PinsTheSSEKey(t *testing.T) {
	const (
		key    = "arn:aws:kms:us-west-2:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab"
		sseKey = "s3:x-amz-server-side-encryption-aws-kms-key-id"
	)
	type stmt struct {
		Sid       string
		Effect    string
		Action    []string
		Resource  policyResource
		Condition map[string]map[string][]string
	}
	for _, writeOnly := range []bool{true, false} {
		for _, kms := range []string{key, ""} {
			out, err := WriterIAMPolicy(WriterPolicyOptions{Bucket: "fleet-bucket", DataPrefix: "writers/w1",
				ControlPrefix: "base/fleet/w1", KMSKeyARN: kms, WriteOnly: writeOnly})
			if err != nil {
				t.Fatal(err)
			}
			var doc struct{ Statement []stmt }
			if err := json.Unmarshal([]byte(out), &doc); err != nil {
				t.Fatalf("invalid JSON: %v", err)
			}
			var pins []stmt
			for _, s := range doc.Statement {
				if _, ok := s.Condition["StringNotEquals"][sseKey]; ok {
					pins = append(pins, s)
				}
			}
			if kms == "" {
				if len(pins) != 0 {
					t.Errorf("write-only %v, no key: %d statements pin an SSE key, want none:\n%s", writeOnly, len(pins), out)
				}
				continue
			}
			if len(pins) != 1 {
				t.Fatalf("write-only %v: %d statements pin the SSE key, want one:\n%s", writeOnly, len(pins), out)
			}
			p := pins[0]
			if p.Effect != "Deny" || len(p.Action) != 1 || p.Action[0] != "s3:PutObject" {
				t.Errorf("write-only %v: the pin is %s %v, want Deny [s3:PutObject]", writeOnly, p.Effect, p.Action)
			}
			if len(p.Resource) != 1 || p.Resource[0] != "arn:aws:s3:::fleet-bucket/writers/w1/*" {
				t.Errorf("write-only %v: the pin covers %v, want the writer's objects", writeOnly, p.Resource)
			}
			if got := p.Condition["StringNotEquals"][sseKey]; len(got) != 1 || got[0] != key {
				t.Errorf("write-only %v: the pin allows %v, want only the fleet key %s", writeOnly, got, key)
			}
			// A write that names no KMS key has no value for the condition
			// key, and StringNotEquals holds of a missing key: without the
			// Null test the pin denied every SSE-S3 write.
			if got := p.Condition["Null"][sseKey]; len(got) != 1 || got[0] != "false" {
				t.Errorf("write-only %v: the pin's Null test is %v, want [false], so a write naming no KMS key passes", writeOnly, got)
			}
		}
	}
}
