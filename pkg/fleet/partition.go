package fleet

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// ErrPartitionMismatch means the region a writer policy is for and its KMS
// key ARN are in different AWS partitions, or the key ARN's own region isn't
// in its partition (#1763): no account is in both, so part of the policy
// would grant nothing.
var ErrPartitionMismatch = errors.New("the region and the KMS key ARN are in different AWS partitions")

// ErrUnknownPartition means a KMS key ARN names a partition that isn't one of
// AWS's (#1763). Most likely it is misspelt (aws-gov for aws-us-gov), and a
// policy whose ARNs named it would match nothing.
var ErrUnknownPartition = errors.New("unknown AWS partition")

// ErrInvalidRegion means a writer policy's region isn't written as an AWS
// region is: lower case, with no spaces (#1770 review).
var ErrInvalidRegion = errors.New("not an AWS region name")

// regionName is how every AWS region is written: lower-case words and
// numbers joined by hyphens. The SDK looks a region up as it is given, so
// CN-NORTH-1 or "cn-north-1 " matched no partition and was taken to be in
// aws.
var regionName = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// awsPartition is one AWS partition: its ARN name and the regions in it, by
// name and by pattern. The table is the AWS SDK's (aws-sdk-go-v2 v1.48.0,
// internal/endpoints/awsrulesfn/partitions.go), which can't be imported.
type awsPartition struct {
	id string
	// named are the SDK's regions of the partition, by name. They are matched
	// before any partition's pattern, as the SDK matches them; the
	// aws-*-global pseudo-regions match no pattern.
	named   []string
	regions *regexp.Regexp
}

var awsPartitions = []awsPartition{
	{"aws", []string{
		"af-south-1", "ap-east-1", "ap-east-2", "ap-northeast-1", "ap-northeast-2", "ap-northeast-3", "ap-south-1",
		"ap-south-2", "ap-southeast-1", "ap-southeast-2", "ap-southeast-3", "ap-southeast-4", "ap-southeast-5",
		"ap-southeast-6", "ap-southeast-7", "aws-global", "ca-central-1", "ca-west-1", "eu-central-1", "eu-central-2",
		"eu-north-1", "eu-south-1", "eu-south-2", "eu-west-1", "eu-west-2", "eu-west-3", "il-central-1", "me-central-1",
		"me-south-1", "me-west-1", "mx-central-1", "sa-east-1", "sa-west-1", "us-east-1", "us-east-2", "us-west-1",
		"us-west-2",
	}, regexp.MustCompile(`^(us|eu|ap|sa|ca|me|af|il|mx)-\w+-\d+$`)},
	{"aws-cn", []string{"aws-cn-global", "cn-north-1", "cn-northwest-1"}, regexp.MustCompile(`^cn-\w+-\d+$`)},
	{"aws-us-gov", []string{"aws-us-gov-global", "us-gov-east-1", "us-gov-west-1"}, regexp.MustCompile(`^us-gov-\w+-\d+$`)},
	{"aws-iso", []string{"aws-iso-global", "us-iso-east-1", "us-iso-west-1"}, regexp.MustCompile(`^us-iso-\w+-\d+$`)},
	{"aws-iso-b", []string{"aws-iso-b-global", "us-isob-east-1", "us-isob-west-1"}, regexp.MustCompile(`^us-isob-\w+-\d+$`)},
	{"aws-iso-e", []string{"aws-iso-e-global", "eu-isoe-west-1"}, regexp.MustCompile(`^eu-isoe-\w+-\d+$`)},
	{"aws-iso-f", []string{"aws-iso-f-global", "us-isof-east-1", "us-isof-south-1"}, regexp.MustCompile(`^us-isof-\w+-\d+$`)},
	{"aws-eusc", []string{"eusc-de-east-1"}, regexp.MustCompile(`^eusc-(de)-\w+-\d+$`)},
}

// PartitionOfRegion returns the AWS partition region is in: aws-cn for
// cn-north-1 or aws-cn-global, aws-us-gov for us-gov-west-1 or its FIPS
// forms, and so on. As the AWS SDK finds it: a region the SDK names first,
// then the partitions' patterns, and a region that matches none is taken to
// be in aws.
func PartitionOfRegion(region string) string {
	if id, ok := regionPartition(region); ok {
		return id
	}
	return "aws"
}

// regionPartition returns the AWS partition region is in, as
// PartitionOfRegion finds it, and whether region is in one: false for a
// region that matches none.
func regionPartition(region string) (string, bool) {
	region = withoutFIPS(region)
	for _, p := range awsPartitions {
		if slices.Contains(p.named, region) {
			return p.id, true
		}
	}
	for _, p := range awsPartitions {
		if p.regions.MatchString(region) {
			return p.id, true
		}
	}
	return "", false
}

// withoutFIPS is the region a FIPS pseudo-region names, as the S3 client
// finds it (#1770 review round 2): fips-us-gov-west-1, us-gov-west-1-fips and
// us-gov-fips-west-1 are us-gov-west-1, with FIPS endpoints. They match no
// region name or pattern, so they were taken to be in aws while the requests
// went to GovCloud. The steps are the SDK's: "-fips-" becomes "-", then
// "fips-" and "-fips" are dropped. The S3 client applies them to its region
// (service/s3 v1.116.0, endpoints.go finalizeClientEndpointResolverOptions),
// and its endpoint rules resolve the region the same way, through
// internal/endpoints.MapFIPSRegion (aws-sdk-go-v2 v1.48.0).
func withoutFIPS(region string) string {
	region = strings.ReplaceAll(region, "-fips-", "-")
	region = strings.ReplaceAll(region, "fips-", "")
	return strings.ReplaceAll(region, "-fips", "")
}

// CheckRegionName refuses a region not written as an AWS region is, lower
// case with no spaces, with an error wrapping ErrInvalidRegion (#1770
// review): the SDK finds no partition for CN-NORTH-1 or "cn-north-1 ", and
// such a region was taken to be in aws.
func CheckRegionName(region string) error {
	if regionName.MatchString(region) {
		return nil
	}
	return fmt.Errorf("%w: %q: a region is written in lower case with no spaces, such as us-east-1 or cn-north-1",
		ErrInvalidRegion, region)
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
// region not written as one is refused, and so is a KMS key ARN whose
// partition isn't AWS's, isn't its own region's, or isn't region's.
func policyPartition(region, kmsKeyARN string) (awsPartition, error) {
	id := "aws"
	if region != "" {
		if err := CheckRegionName(region); err != nil {
			return awsPartition{}, err
		}
		id = PartitionOfRegion(region)
	}
	// arn:PARTITION:kms:REGION:ACCOUNT:key/KEY-ID, checked by checkKMSKeyARN.
	if parts := strings.SplitN(kmsKeyARN, ":", 5); len(parts) == 5 && parts[0] == "arn" {
		keyPart, keyRegion := parts[1], parts[3]
		_, known := partitionByID(keyPart)
		switch {
		case !known:
			return awsPartition{}, fmt.Errorf("%w %q in the KMS key %s: the AWS partitions are %s, and a policy whose ARNs "+
				"named another matches nothing", ErrUnknownPartition, keyPart, kmsKeyARN, partitionIDs())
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

// partitionIDs lists the AWS partitions.
func partitionIDs() string {
	ids := make([]string, 0, len(awsPartitions))
	for _, p := range awsPartitions {
		ids = append(ids, p.id)
	}
	return strings.Join(ids, ", ")
}
