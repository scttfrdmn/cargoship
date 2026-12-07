package cmd

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/config"
)

// regionFlagUsage is the help of every command's --region flag. The flag
// defaults to "" on every command (#986); a baked-in default was passed to the
// SDK as an explicit region and hid AWS_REGION and the profile's region.
const regionFlagUsage = "AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)"

// loadAWSConfig is the one way a command loads its AWS config (#986). The
// region is, in order: regionFlag; the SDK chain (AWS_REGION,
// AWS_DEFAULT_REGION, the profile's region); the config file's aws.region
// (#989); bucket's own region, when bucket is set; us-east-1. The returned
// config's Region is never empty. The profile is --profile, else AWS_PROFILE /
// AWS_DEFAULT_PROFILE, else the config file's aws.profile, else "default".
// The environment beats the file, as usual.
//
// A configured region that isn't the bucket's is corrected on the first
// request by the clients newS3Client makes, not here, so a right one costs no
// extra request.
func loadAWSConfig(ctx context.Context, regionFlag, bucket string) (aws.Config, error) {
	return loadAWSConfigForProfile(ctx, "", regionFlag, bucket)
}

// loadAWSConfigForProfile is loadAWSConfig for a command with a --profile flag.
func loadAWSConfigForProfile(ctx context.Context, profile, regionFlag, bucket string) (aws.Config, error) {
	return loadAWSConfigWith(ctx, cargoconfig.RegionalConfigOptions{
		Region:  regionFlag,
		Profile: profile,
		Bucket:  bucket,
	})
}

// loadAWSConfigWith is loadAWSConfig with every option exposed.
func loadAWSConfigWith(ctx context.Context, o cargoconfig.RegionalConfigOptions) (aws.Config, error) {
	cfg, _, err := loadAWSConfigSource(ctx, o)
	return cfg, err
}

// loadAWSConfigSource is loadAWSConfigWith, and also says which step of the
// order chose the region.
func loadAWSConfigSource(ctx context.Context, o cargoconfig.RegionalConfigOptions) (aws.Config, cargoconfig.RegionSource, error) {
	// #989: the config file's aws.region and aws.profile, below the flags and
	// the environment.
	s := userSettings()
	if o.ConfigRegion == "" {
		o.ConfigRegion = s.Region
	}
	profileFromFile := o.Profile == "" && fileProfile(s) != ""
	if profileFromFile {
		o.Profile = s.Profile
	}
	cfg, source, err := cargoconfig.LoadRegionalConfig(ctx, o)
	if err != nil {
		if profileFromFile {
			// Name the file: the profile wasn't on the command line.
			return aws.Config{}, "", fmt.Errorf("%s sets aws.profile %q (fix or remove it): %w", s.Path, s.Profile, err)
		}
		return aws.Config{}, "", err
	}
	slog.Debug("Resolved AWS region", "region", cfg.Region, "source", string(source))
	return cfg, source, nil
}

// fileProfile is the config file's aws.profile when the environment names no
// profile (AWS_PROFILE, AWS_DEFAULT_PROFILE beat the file), else "".
func fileProfile(s *config.FileSettings) string {
	if os.Getenv("AWS_PROFILE") != "" || os.Getenv("AWS_DEFAULT_PROFILE") != "" {
		return ""
	}
	return s.Profile
}

// resolveRegion returns the region of a command that names no bucket: the
// --region flag, else the SDK chain's region, else the config file's
// aws.region, else us-east-1.
func resolveRegion(ctx context.Context, regionFlag string) string {
	cfg, err := loadAWSConfig(ctx, regionFlag, "")
	if err != nil {
		if regionFlag != "" {
			return regionFlag
		}
		return cargoconfig.DefaultRegion
	}
	return cfg.Region
}

// settleBucketRegion sends one HeadBucket through c so that a configured region
// that isn't the bucket's is corrected now, and returns the bucket's region. A
// command calls it only where it records or prices by region before its first
// S3 request. The HeadBucket's own error is left to the command's real
// requests to report.
func settleBucketRegion(ctx context.Context, c *s3.Client, bucket string) string {
	_, _ = c.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(bucket)})
	return cargoconfig.ClientBucketRegion(c, bucket)
}

// newS3Client makes an S3 client from cfg that follows S3's wrong-region
// answers to the bucket's region, with a note on stderr (#986), and doesn't
// log each GET the SDK can't checksum (#1631).
func newS3Client(cfg aws.Config, optFns ...func(*s3.Options)) *s3.Client {
	return s3.NewFromConfig(cfg, append([]func(*s3.Options){cargoconfig.WithBucketRegionRedirect(os.Stderr), cargoconfig.WithoutChecksumSkipLogs}, optFns...)...)
}

// newKMSClient makes a KMS client from cfg that moves to bucket's region if
// s3Client is redirected there, so manifest encryption and decryption stay in
// the bucket's region with S3.
func newKMSClient(cfg aws.Config, s3Client *s3.Client, bucket string) *kms.Client {
	return kms.NewFromConfig(cfg, cargoconfig.FollowBucketRegion(s3Client, bucket))
}
