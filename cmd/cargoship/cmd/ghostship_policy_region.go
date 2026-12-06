package cmd

import (
	"context"
	"errors"
	"fmt"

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
func writerPolicyRegion(ctx context.Context, profile, regionFlag, kmsKeyARN string) (string, error) {
	if regionFlag != "" || kmsKeyARN != "" {
		return regionFlag, nil
	}
	cfg, err := loadAWSConfigForProfile(ctx, profile, "", "")
	if err != nil {
		return "", fmt.Errorf("find the region whose partition the policy is in (or pass --region): %w", err)
	}
	if cfg.Region == "" {
		return cargoconfig.DefaultRegion, nil
	}
	return cfg.Region, nil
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
