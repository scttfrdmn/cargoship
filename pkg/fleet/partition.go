package fleet

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// ErrPartitionMismatch means the region a writer policy is for and its KMS
// key ARN are in different AWS partitions, or the key ARN's own region isn't
// in its partition (#1763): no account is in both, so part of the policy
// would grant nothing.
var ErrPartitionMismatch = errors.New("the region and the KMS key ARN are in different AWS partitions")

// ErrUnknownPartition means a KMS key ARN names a partition CargoShip has no
// service domain for, so the write-only policy's kms:ViaService condition
// can't name S3 there (#1763).
var ErrUnknownPartition = errors.New("unknown AWS partition")

// awsPartition is one AWS partition: its ARN name, the regions in it, and the
// domain its service endpoints are under. The table is the AWS SDK's
// (aws-sdk-go-v2 internal/endpoints/awsrulesfn/partitions.go), which can't be
// imported.
type awsPartition struct {
	id        string
	regions   *regexp.Regexp
	dnsSuffix string
}

var awsPartitions = []awsPartition{
	{"aws", regexp.MustCompile(`^(us|eu|ap|sa|ca|me|af|il|mx)-\w+-\d+$`), "amazonaws.com"},
	{"aws-cn", regexp.MustCompile(`^cn-\w+-\d+$`), "amazonaws.com.cn"},
	{"aws-us-gov", regexp.MustCompile(`^us-gov-\w+-\d+$`), "amazonaws.com"},
	{"aws-iso", regexp.MustCompile(`^us-iso-\w+-\d+$`), "c2s.ic.gov"},
	{"aws-iso-b", regexp.MustCompile(`^us-isob-\w+-\d+$`), "sc2s.sgov.gov"},
	{"aws-iso-e", regexp.MustCompile(`^eu-isoe-\w+-\d+$`), "cloud.adc-e.uk"},
	{"aws-iso-f", regexp.MustCompile(`^us-isof-\w+-\d+$`), "csp.hci.ic.gov"},
	{"aws-eusc", regexp.MustCompile(`^eusc-(de)-\w+-\d+$`), "amazonaws.eu"},
}

// PartitionOfRegion returns the AWS partition region is in: aws-cn for
// cn-north-1, aws-us-gov for us-gov-west-1, and so on. A region that matches
// no partition is taken to be in aws, as the AWS SDK takes it.
func PartitionOfRegion(region string) string {
	for _, p := range awsPartitions {
		if p.regions.MatchString(region) {
			return p.id
		}
	}
	return "aws"
}

// partitionByID returns the partition named id.
func partitionByID(id string) (awsPartition, bool) {
	for _, p := range awsPartitions {
		if p.id == id {
			return p, true
		}
	}
	return awsPartition{}, false
}

// policyPartition returns the partition a writer policy's ARNs are in
// (#1763): the KMS key ARN's when there is one, else region's, else aws. A
// KMS key ARN whose partition isn't its own region's, or isn't region's, is
// refused.
func policyPartition(region, kmsKeyARN string) (awsPartition, error) {
	id := "aws"
	if region != "" {
		id = PartitionOfRegion(region)
	}
	// arn:PARTITION:kms:REGION:ACCOUNT:key/KEY-ID, checked by checkKMSKeyARN.
	if parts := strings.SplitN(kmsKeyARN, ":", 5); len(parts) == 5 && parts[0] == "arn" {
		keyPart, keyRegion := parts[1], parts[3]
		_, known := partitionByID(keyPart)
		switch {
		case !known:
			return awsPartition{}, fmt.Errorf("%w %q (the KMS key %s): a writer policy can be made for %s", ErrUnknownPartition,
				keyPart, kmsKeyARN, partitionIDs())
		case PartitionOfRegion(keyRegion) != keyPart:
			return awsPartition{}, fmt.Errorf("%w: the KMS key %s names the partition %s and the region %s, which is in %s",
				ErrPartitionMismatch, kmsKeyARN, keyPart, keyRegion, PartitionOfRegion(keyRegion))
		case region != "" && keyPart != id:
			return awsPartition{}, fmt.Errorf("%w: region %s is in %s, and the KMS key %s is in %s; pass the region the "+
				"bucket and the key are in", ErrPartitionMismatch, region, id, kmsKeyARN, keyPart)
		}
		id = keyPart
	}
	p, _ := partitionByID(id) // a region's partition is always in the table
	return p, nil
}

// partitionIDs lists the partitions a writer policy can be made for.
func partitionIDs() string {
	ids := make([]string, 0, len(awsPartitions))
	for _, p := range awsPartitions {
		ids = append(ids, p.id)
	}
	return strings.Join(ids, ", ")
}
