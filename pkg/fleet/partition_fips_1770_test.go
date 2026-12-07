package fleet

import (
	"errors"
	"strings"
	"testing"
)

// TestPartitionOfRegion_FIPSForms pins round 2 of the #1770 review: a FIPS
// pseudo-region (fips-us-gov-west-1, us-gov-west-1-fips, or one with -fips-
// inside) matched no region name or pattern and was taken to be in aws. The
// S3 client strips the FIPS part and sends its requests to the region it
// names, with FIPS on (service/s3 v1.116.0, endpoints.go:185-196), so the
// requests went to GovCloud under a policy for arn:aws:.
func TestPartitionOfRegion_FIPSForms(t *testing.T) {
	for region, want := range map[string]string{
		"fips-us-gov-west-1": "aws-us-gov", "us-gov-west-1-fips": "aws-us-gov", "us-gov-fips-west-1": "aws-us-gov",
		"fips-us-gov-east-1": "aws-us-gov", "us-gov-east-1-fips": "aws-us-gov",
		"fips-us-east-1": "aws", "us-east-1-fips": "aws", "us-fips-east-1": "aws",
	} {
		if got := PartitionOfRegion(region); got != want {
			t.Errorf("PartitionOfRegion(%q) = %s, want %s", region, got, want)
		}
	}
}

// TestWriterIAMPolicy_FIPSRegionsArePartitionsRegions: a writer policy for a
// FIPS pseudo-region is in that region's partition, and is checked against a
// KMS key's as that region is (#1770 review round 2).
func TestWriterIAMPolicy_FIPSRegionsArePartitionsRegions(t *testing.T) {
	const govKey = "arn:aws-us-gov:kms:us-gov-west-1:111122223333:key/abcd"
	const awsKey = "arn:aws:kms:us-east-1:111122223333:key/abcd"
	for _, tc := range []struct {
		region, kms, partition string
	}{
		{"fips-us-gov-west-1", "", "aws-us-gov"},
		{"us-gov-west-1-fips", "", "aws-us-gov"},
		{"us-gov-fips-west-1", "", "aws-us-gov"},
		{"fips-us-gov-west-1", govKey, "aws-us-gov"},
		{"us-gov-west-1-fips", govKey, "aws-us-gov"},
		{"fips-us-east-1", "", "aws"},
		{"us-east-1-fips", awsKey, "aws"},
	} {
		t.Run(tc.region+" "+tc.kms, func(t *testing.T) {
			policy, err := WriterIAMPolicy(WriterPolicyOptions{Bucket: "b", DataPrefix: "writers/w1", KMSKeyARN: tc.kms, Region: tc.region})
			if err != nil {
				t.Fatalf("WriterIAMPolicy: %v", err)
			}
			arns, _ := policyARNsAndViaService(t, policy)
			if len(arns) == 0 {
				t.Fatal("the policy has no ARNs")
			}
			for _, arn := range arns {
				if !strings.HasPrefix(arn, "arn:"+tc.partition+":") {
					t.Errorf("%s is not in %s", arn, tc.partition)
				}
			}
		})
	}
	// A FIPS GovCloud region and a commercial key, or the other way about,
	// are in different partitions.
	for _, tc := range []struct{ region, kms string }{
		{"us-gov-west-1-fips", awsKey},
		{"fips-us-gov-west-1", awsKey},
		{"us-east-1-fips", govKey},
	} {
		_, err := WriterIAMPolicy(WriterPolicyOptions{Bucket: "b", DataPrefix: "writers/w1", KMSKeyARN: tc.kms, Region: tc.region})
		if !errors.Is(err, ErrPartitionMismatch) {
			t.Errorf("%s with %s: err = %v, want %v", tc.region, tc.kms, err, ErrPartitionMismatch)
		}
	}
}
