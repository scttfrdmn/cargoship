package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// writerPolicyRegion is the region whose partition a writer policy's ARNs
// are in (#1763): --region; else none, when --kms-key-arn names the
// partition; else the region the AWS SDK finds for profile (AWS_REGION, the
// profile, the config file's aws.region), else us-east-1, which is in aws. It
// makes no AWS call. A profile it can't load is an error (#1770 review): it
// was taken to mean us-east-1, so the policy was made for aws whatever
// partition the writer is in.
//
// A region not written as one is a usage error that names what set it
// (#1770 review round 2): with no --region it may be the environment's, the
// profile's or the config file's.
func writerPolicyRegion(ctx context.Context, profile, regionFlag, kmsKeyARN string) (string, error) {
	if kmsKeyARN != "" && regionFlag == "" {
		return "", nil
	}
	region, setBy := regionFlag, "--region"
	if region == "" {
		cfg, source, err := loadAWSConfigSource(ctx, cargoconfig.RegionalConfigOptions{Profile: profile})
		if err != nil {
			return "", fmt.Errorf("find the region whose partition the policy is in (or pass --region): %w", err)
		}
		region, setBy = cfg.Region, regionSetBy(source)
		if region == "" {
			region = cargoconfig.DefaultRegion
		}
	}
	if err := fleet.CheckRegionName(region); err != nil {
		return "", fmt.Errorf("%w: %s sets the region: %w", ErrUsage, setBy, err)
	}
	return region, nil
}

// regionSetBy names what set a region loadAWSConfigSource found at source:
// AWS_REGION or AWS_DEFAULT_REGION, which the SDK reads in that order before
// the profile, the profile, or the config file's aws.region.
func regionSetBy(source cargoconfig.RegionSource) string {
	switch source {
	case cargoconfig.RegionFromSDK:
		for _, env := range []string{"AWS_REGION", "AWS_DEFAULT_REGION"} {
			if os.Getenv(env) != "" {
				return env
			}
		}
		return "the AWS profile"
	case cargoconfig.RegionFromConfigFile:
		return "aws.region in " + userSettings().Path
	}
	return string(source)
}

// isWriterPolicyUsage reports whether err, from fleet.WriterIAMPolicy, is the
// command line's fault (exit 2): a metacharacter in a name (#1613), a
// --kms-key-arn that isn't a key ARN (#1651), or a region and key in
// different partitions, a key in no AWS partition, or a region not written
// as one (#1763).
func isWriterPolicyUsage(err error) bool {
	return errors.Is(err, fleet.ErrIAMMetacharacter) || errors.Is(err, fleet.ErrInvalidKMSKeyARN) ||
		errors.Is(err, fleet.ErrPartitionMismatch) || errors.Is(err, fleet.ErrUnknownPartition) ||
		errors.Is(err, fleet.ErrInvalidRegion)
}
