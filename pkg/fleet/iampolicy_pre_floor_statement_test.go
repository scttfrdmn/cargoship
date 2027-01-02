package fleet

import (
	"encoding/json"
	"reflect"
	"testing"
)

// TestPreFloorListStatement pins the statement a denied look's way on
// names (#3250 review): the one of the policy WriterIAMPolicy emits for the
// same options, in its partition, which the region or the KMS key ARN
// names, and the partition it names known but for a region in none, or
// none; for no data prefix, the listing of "/*". A bucket or prefix the
// policy refuses is refused.
func TestPreFloorListStatement(t *testing.T) {
	const key = "arn:aws-cn:kms:cn-north-1:111122223333:key/abcd"
	for _, tc := range []struct {
		name   string
		o      WriterPolicyOptions
		arn    string
		prefix string
		known  bool
	}{
		{"aws", WriterPolicyOptions{Bucket: "b", DataPrefix: "writers/w1", Region: "us-west-2"}, "arn:aws:s3:::b",
			"/writers/w1/*", true},
		{"aws-cn", WriterPolicyOptions{Bucket: "b", DataPrefix: "base/writers/w1", Region: "cn-north-1"},
			"arn:aws-cn:s3:::b", "/base/writers/w1/*", true},
		{"a FIPS region of GovCloud", WriterPolicyOptions{Bucket: "b", DataPrefix: "writers/w1", Region: "fips-us-gov-west-1"},
			"arn:aws-us-gov:s3:::b", "/writers/w1/*", true},
		{"the key's partition", WriterPolicyOptions{Bucket: "b", DataPrefix: "writers/w1", KMSKeyARN: key},
			"arn:aws-cn:s3:::b", "/writers/w1/*", true},
		{"no region", WriterPolicyOptions{Bucket: "b", DataPrefix: "writers/w1/"}, "arn:aws:s3:::b", "/writers/w1/*", false},
		{"a region in no partition", WriterPolicyOptions{Bucket: "b", DataPrefix: "writers/w1", Region: "garage"},
			"arn:aws:s3:::b", "/writers/w1/*", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, known, err := PreFloorListStatement(tc.o)
			if err != nil {
				t.Fatal(err)
			}
			if known != tc.known {
				t.Errorf("partition known = %v, want %v", known, tc.known)
			}
			var st, want any
			if err := json.Unmarshal([]byte(got), &st); err != nil {
				t.Fatalf("%v: %s", err, got)
			}
			if err := json.Unmarshal([]byte(`{"Sid":"WriterListPreFloorTrees","Effect":"Allow","Action":["s3:ListBucket"],`+
				`"Resource":"`+tc.arn+`","Condition":{"StringLike":{"s3:prefix":["`+tc.prefix+`"]}}}`), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(st, want) {
				t.Errorf("statement = %s, want %v", got, want)
			}
			policy, err := WriterIAMPolicy(tc.o)
			if err != nil {
				t.Fatal(err)
			}
			var doc struct{ Statement []map[string]any }
			if err := json.Unmarshal([]byte(policy), &doc); err != nil {
				t.Fatal(err)
			}
			var of any
			for _, s := range doc.Statement {
				if s["Sid"] == "WriterListPreFloorTrees" {
					of = any(s)
				}
			}
			if !reflect.DeepEqual(of, st) {
				t.Errorf("the policy's statement is %v, not the one named, %s", of, got)
			}
		})
	}

	t.Run("the whole bucket", func(t *testing.T) {
		got, _, err := PreFloorListStatement(WriterPolicyOptions{Bucket: "b"})
		if err != nil {
			t.Fatal(err)
		}
		if want := `{"Sid":"WriterListPreFloorTrees","Effect":"Allow","Action":["s3:ListBucket"],"Resource":"arn:aws:s3:::b",` +
			`"Condition":{"StringLike":{"s3:prefix":["/*"]}}}`; got != want {
			t.Errorf("statement = %s, want %s", got, want)
		}
	})

	for _, o := range []WriterPolicyOptions{{}, {Bucket: "b", DataPrefix: "writers/*"}, {Bucket: "b?"},
		{Bucket: "b", DataPrefix: "writers/w1", Region: "US-WEST-2"}} {
		if _, _, err := PreFloorListStatement(o); err == nil {
			t.Errorf("%+v: no error", o)
		} else if _, perr := WriterIAMPolicy(o); perr == nil || err.Error() != perr.Error() {
			t.Errorf("%+v: refused with %v, the policy with %v", o, err, perr)
		}
	}
}
