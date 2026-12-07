package fleet

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// policyARNsAndViaService returns every Resource ARN of policy, and the
// kms:ViaService values its conditions name.
func policyARNsAndViaService(t *testing.T, policy string) (arns, via []string) {
	t.Helper()
	var doc struct {
		Statement []struct {
			Resource  json.RawMessage
			Condition map[string]map[string][]string
		}
	}
	if err := json.Unmarshal([]byte(policy), &doc); err != nil {
		t.Fatalf("policy is not JSON: %v\n%s", err, policy)
	}
	for _, s := range doc.Statement {
		var one string
		if json.Unmarshal(s.Resource, &one) == nil {
			arns = append(arns, one)
		} else {
			var many []string
			if err := json.Unmarshal(s.Resource, &many); err != nil {
				t.Fatalf("Resource %s: %v", s.Resource, err)
			}
			arns = append(arns, many...)
		}
		for _, keys := range s.Condition {
			via = append(via, keys["kms:ViaService"]...)
		}
	}
	return arns, via
}

// TestWriterIAMPolicy_ARNsAreInTheRegionsPartition pins #1763: every S3 ARN
// of a writer policy named the aws partition (arn:aws:s3:::), so in aws-cn or
// aws-us-gov the policy granted no S3 access. The partition is the region's,
// or the KMS key ARN's. The write-only policy's kms:ViaService is
// s3.*.amazonaws.com in every partition, as the AWS KMS guide says; the first
// fix wrote s3.*.amazonaws.com.cn in aws-cn, which denied every SSE-KMS
// multipart part there (#1770 review).
func TestWriterIAMPolicy_ARNsAreInTheRegionsPartition(t *testing.T) {
	const account = "111122223333"
	for _, tc := range []struct {
		name, region, kms string
		partition, via    string
	}{
		{"no region", "", "", "aws", ""},
		{"a commercial region", "us-west-2", "", "aws", ""},
		{"China", "cn-north-1", "", "aws-cn", ""},
		{"GovCloud", "us-gov-west-1", "", "aws-us-gov", ""},
		{"ISO-B", "us-isob-east-1", "", "aws-iso-b", ""},
		{"European Sovereign Cloud", "eusc-de-east-1", "", "aws-eusc", ""},
		{"a commercial key", "us-west-2", "arn:aws:kms:us-west-2:" + account + ":key/abcd", "aws", "s3.*.amazonaws.com"},
		{"China, with a key", "cn-north-1", "arn:aws-cn:kms:cn-north-1:" + account + ":key/abcd", "aws-cn", "s3.*.amazonaws.com"},
		{"a GovCloud key, no region", "", "arn:aws-us-gov:kms:us-gov-west-1:" + account + ":key/abcd", "aws-us-gov", "s3.*.amazonaws.com"},
		{"an ISO key, no region", "", "arn:aws-iso:kms:us-iso-east-1:" + account + ":key/abcd", "aws-iso", "s3.*.amazonaws.com"},
		{"a European Sovereign Cloud key", "eusc-de-east-1", "arn:aws-eusc:kms:eusc-de-east-1:" + account + ":key/abcd", "aws-eusc", "s3.*.amazonaws.com"},
		{"the aws-cn-global pseudo-region", "aws-cn-global", "", "aws-cn", ""},
		{"the aws-us-gov-global pseudo-region", "aws-us-gov-global", "", "aws-us-gov", ""},
	} {
		for _, writeOnly := range []bool{false, true} {
			name := tc.name
			if writeOnly {
				name += ", write-only"
			}
			t.Run(name, func(t *testing.T) {
				policy, err := WriterIAMPolicy(WriterPolicyOptions{
					Bucket: "b", DataPrefix: "writers/w1", ControlPrefix: "base/fleet/w1", KMSKeyARN: tc.kms,
					WriteOnly: writeOnly, Region: tc.region,
				})
				if err != nil {
					t.Fatalf("WriterIAMPolicy: %v", err)
				}
				arns, via := policyARNsAndViaService(t, policy)
				for _, arn := range arns {
					if !strings.HasPrefix(arn, "arn:"+tc.partition+":") {
						t.Errorf("Resource %s is not in the %s partition", arn, tc.partition)
					}
				}
				want := []string(nil)
				if writeOnly && tc.via != "" {
					want = []string{tc.via}
				}
				if strings.Join(via, ",") != strings.Join(want, ",") {
					t.Errorf("kms:ViaService = %q, want %q", via, want)
				}
			})
		}
	}
}

// TestWriterIAMPolicy_RefusesAKeyInAnotherPartition: a region and a KMS key
// in different partitions can't both be right, a partition CargoShip doesn't
// know is most likely misspelt, and a region not written as one maps to no
// partition the SDK would (#1770 review: CN-NORTH-1 was taken to be in aws).
func TestWriterIAMPolicy_RefusesAKeyInAnotherPartition(t *testing.T) {
	for _, tc := range []struct {
		name, region, kms string
		want              error
	}{
		{"a GovCloud key, a commercial region", "us-west-2", "arn:aws-us-gov:kms:us-gov-west-1:111122223333:key/abcd", ErrPartitionMismatch},
		{"a commercial key, a China region", "cn-north-1", "arn:aws:kms:us-west-2:111122223333:key/abcd", ErrPartitionMismatch},
		{"a key whose region isn't in its partition", "", "arn:aws:kms:cn-north-1:111122223333:key/abcd", ErrPartitionMismatch},
		{"an unknown partition", "", "arn:aws-mars:kms:mars-north-1:111122223333:key/abcd", ErrUnknownPartition},
		{"a misspelt partition", "", "arn:aws-gov:kms:us-gov-west-1:111122223333:key/abcd", ErrUnknownPartition},
		{"an upper-case region", "CN-NORTH-1", "", ErrInvalidRegion},
		{"a mixed-case region", "Us-Gov-West-1", "", ErrInvalidRegion},
		{"a trailing space", "cn-north-1 ", "", ErrInvalidRegion},
		{"a leading space", " us-gov-west-1", "", ErrInvalidRegion},
		{"a space inside", "us gov-west-1", "", ErrInvalidRegion},
		{"an upper-case region with a key", "US-WEST-2", "arn:aws:kms:us-west-2:111122223333:key/abcd", ErrInvalidRegion},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := WriterIAMPolicy(WriterPolicyOptions{Bucket: "b", DataPrefix: "writers/w1", KMSKeyARN: tc.kms, Region: tc.region})
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

// TestWriterIAMPolicy_UnknownPartitionSaysWhy: the refusal names the
// partitions there are, and why another is refused (#1770 review: it gave a
// service domain as the reason, which the policy no longer needs).
func TestWriterIAMPolicy_UnknownPartitionSaysWhy(t *testing.T) {
	_, err := WriterIAMPolicy(WriterPolicyOptions{Bucket: "b", KMSKeyARN: "arn:aws-gov:kms:us-gov-west-1:111122223333:key/abcd"})
	if err == nil {
		t.Fatal("an unknown partition was accepted")
	}
	for _, want := range []string{`"aws-gov"`, "aws-us-gov", "matches nothing"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%v: no %q", err, want)
		}
	}
}

// TestPartitionOfRegion: the SDK's region names first, then its patterns,
// else aws, as the SDK finds a region's partition (#1770 review: the pseudo-
// regions such as aws-cn-global were taken to be in aws).
func TestPartitionOfRegion(t *testing.T) {
	for region, want := range map[string]string{
		"us-east-1": "aws", "ap-southeast-7": "aws", "aws-global": "aws", "xx-nowhere-9": "aws", "": "aws",
		"cn-north-1": "aws-cn", "cn-northwest-1": "aws-cn", "aws-cn-global": "aws-cn",
		"us-gov-west-1": "aws-us-gov", "us-gov-east-1": "aws-us-gov", "aws-us-gov-global": "aws-us-gov",
		"us-iso-east-1": "aws-iso", "aws-iso-global": "aws-iso",
		"us-isob-east-1": "aws-iso-b", "aws-iso-b-global": "aws-iso-b",
		"eu-isoe-west-1": "aws-iso-e", "aws-iso-e-global": "aws-iso-e",
		"us-isof-south-1": "aws-iso-f", "aws-iso-f-global": "aws-iso-f",
		"eusc-de-east-1": "aws-eusc",
	} {
		if got := PartitionOfRegion(region); got != want {
			t.Errorf("PartitionOfRegion(%q) = %s, want %s", region, got, want)
		}
	}
}
