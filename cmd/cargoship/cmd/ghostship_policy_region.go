package cmd

import (
	"context"
	"errors"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// writerPolicyRegion is the region whose partition a writer policy's ARNs
// are in (#1763): --region; else none, when --kms-key-arn names the
// partition; else the region the AWS SDK finds for profile (AWS_REGION, the
// profile, the config file's aws.region), else us-east-1. It makes no AWS
// call.
func writerPolicyRegion(ctx context.Context, profile, regionFlag, kmsKeyARN string) string {
	if regionFlag != "" || kmsKeyARN != "" {
		return regionFlag
	}
	cfg, err := loadAWSConfigForProfile(ctx, profile, "", "")
	if err != nil || cfg.Region == "" {
		return cargoconfig.DefaultRegion
	}
	return cfg.Region
}

// isWriterPolicyUsage reports whether err, from fleet.WriterIAMPolicy, is the
// command line's fault (exit 2): a metacharacter in a name (#1613), a
// --kms-key-arn that isn't a key ARN (#1651), or a region and key in
// different partitions, or one with no known service domain (#1763).
func isWriterPolicyUsage(err error) bool {
	return errors.Is(err, fleet.ErrIAMMetacharacter) || errors.Is(err, fleet.ErrInvalidKMSKeyARN) ||
		errors.Is(err, fleet.ErrPartitionMismatch) || errors.Is(err, fleet.ErrUnknownPartition)
}
