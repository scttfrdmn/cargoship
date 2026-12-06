package fleet

import (
	"strings"
	"testing"
)

// TestWriterConfigRead_ExactKeys pins #1610. WriterConfigRead granted
// GetObject on <control prefix>/*, so a fleet whose base sat under another
// fleet's control prefix (s3://B/nas/fleet/w1) was readable by that fleet's
// writer w1: the nested fleet's configs, and its writers' data, chunks
// included. A writer reads exactly two objects there, its config and the
// signature (PullSignedConfig), so the grant is on those two keys.
func TestWriterConfigRead_ExactKeys(t *testing.T) {
	for _, writeOnly := range []bool{true, false} {
		out, err := WriterIAMPolicy(WriterPolicyOptions{
			Bucket: "bkt", DataPrefix: "writers/w1", ControlPrefix: "nas/fleet/w1", WriteOnly: writeOnly,
		})
		if err != nil {
			t.Fatal(err)
		}
		const arn = "arn:aws:s3:::bkt/"
		for _, key := range []string{ConfigKey("nas/fleet/w1"), ConfigSigKey("nas/fleet/w1")} {
			if !canGetObject(t, out, arn+key) {
				t.Errorf("write-only=%v: the writer can't read %s, which it pulls", writeOnly, key)
			}
		}
		for _, key := range []string{
			"nas/fleet/w1/writers/x/uploads/u1/shard-00/chunk-0000.tar.zst", // a nested fleet's data
			"nas/fleet/w1/writers/x/status.json",                            // its heartbeats
			"nas/fleet/w1/fleet/y/config.yaml",                              // its configs
			"nas/fleet/w1/config.yaml.bak",                                  // anything else there
			"nas/fleet/w1/old/config.yaml",
		} {
			if canGetObject(t, out, arn+key) {
				t.Errorf("write-only=%v: the writer can read %s under its control prefix", writeOnly, key)
			}
		}
	}
}

// TestValidateBase_FleetSegmentAndIAMMetacharacters pins #1610 and #1613
// (item 4). A base with a fleet segment followed by another sits inside
// another fleet's control prefix, BASE/fleet/<id>/, which that fleet's writer
// <id> reads and `scuttle <id> --purge-data` deletes. A base that ends in its
// fleet segment (corp/fleet) is no writer's control prefix, and v0.51 agents
// run on such bases, so it stays allowed. A base with "*" or "?" is an IAM
// wildcard in the writer's policy resource, and "$" starts a policy variable:
// s3://B/team* granted writer w1 of fleet teamB's prefix too. Both are
// refused, as a writers segment is (#1424).
func TestValidateBase_FleetSegmentAndIAMMetacharacters(t *testing.T) {
	for _, tc := range []struct {
		base, issue string
	}{
		{"nas/fleet/w1", "#1610"},
		{"fleet/b", "#1610"},
		{"a/fleet/b/c", "#1610"},
		{"team*", "#1613"},
		{"team?", "#1613"},
		{"a/${aws:username}", "#1613"},
		{"a$b", "#1613"},
		{"writers", "#1424"},
	} {
		err := ValidateBase(tc.base)
		if err == nil {
			t.Errorf("ValidateBase(%q) = nil, want a refusal", tc.base)
			continue
		}
		if !strings.Contains(err.Error(), tc.issue) {
			t.Errorf("ValidateBase(%q): error does not cite %s: %v", tc.base, tc.issue, err)
		}
	}
	for _, base := range []string{"", "nas", "fleets/a", "my-fleet", "fleet.old", "a/fleetwide", "team-b",
		"fleet", "a/fleet", "corp/fleet", "corp/fleet/"} {
		if err := ValidateBase(base); err != nil {
			t.Errorf("ValidateBase(%q) = %v, want nil", base, err)
		}
	}
}

// TestWriterIAMPolicy_RefusesIAMMetacharacters pins #1613 (item 4) for the
// policy itself: a prefix with "*", "?" or "$" would widen every resource
// built from it, so the policy isn't emitted. iam-policy without a writer id
// doesn't call ValidateBase.
func TestWriterIAMPolicy_RefusesIAMMetacharacters(t *testing.T) {
	for _, o := range []WriterPolicyOptions{
		{Bucket: "bkt", DataPrefix: "team*"},
		{Bucket: "bkt", DataPrefix: "team*/writers/w1"},
		{Bucket: "bkt", DataPrefix: "writers/w1", ControlPrefix: "team?/fleet/w1"},
		{Bucket: "bkt", DataPrefix: "${aws:username}"},
		{Bucket: "bk*", DataPrefix: "writers/w1"},
		// #1662 review: the KMS statements' resource is the ARN as given, so
		// key/* granted GenerateDataKey and Decrypt on every key in the account.
		{Bucket: "bkt", DataPrefix: "writers/w1", KMSKeyARN: "arn:aws:kms:us-east-1:123456789012:key/*"},
		{Bucket: "bkt", DataPrefix: "writers/w1", KMSKeyARN: "arn:aws:kms:us-east-1:123456789012:key/1234?", WriteOnly: true},
	} {
		if out, err := WriterIAMPolicy(o); err == nil {
			t.Errorf("WriterIAMPolicy(%+v) emitted a policy:\n%s", o, out)
		} else if !strings.Contains(err.Error(), "#1613") {
			t.Errorf("WriterIAMPolicy(%+v): error does not explain the metacharacter: %v", o, err)
		}
	}
}
