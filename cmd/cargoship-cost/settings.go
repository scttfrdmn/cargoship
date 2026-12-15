package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"gopkg.in/yaml.v3"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// fileSettings is what a --config file sets itself, apart from the defaults
// loadConfig gives the keys it leaves out (#2395).
type fileSettings struct {
	// region is the file's region, or "".
	region string
	// storageClass is the file's s3.storage_class, or "".
	storageClass string
	// unread are the keys the file sets that cargoship-cost doesn't read,
	// so they have no effect (#2400).
	unread []string
}

// readS3Keys are the s3 keys cargoship-cost reads: storage_class is the
// class an estimate prices, and use_transfer_acceleration: true is refused
// (#1493). It doesn't upload, so the rest of the block has no effect.
var readS3Keys = []string{"storage_class", "use_transfer_acceleration"}

// loadRunConfig is the run's AWSConfig, from the --config file at path, and
// what that file sets itself. No path is DefaultAWSConfig, and no settings.
func loadRunConfig(path string) (*cargoconfig.AWSConfig, fileSettings, error) {
	if path == "" {
		return cargoconfig.DefaultAWSConfig(), fileSettings{}, nil
	}
	cfg, err := loadConfig(path)
	if err != nil {
		return nil, fileSettings{}, err
	}
	own, err := readFileSettings(path)
	if err != nil {
		return nil, fileSettings{}, err
	}
	return cfg, own, nil
}

// readFileSettings is what the --config file at path sets itself. loadConfig
// has already refused a file it can't decode or that holds a key AWSConfig
// doesn't have; this reads the same first document as a tree, which tells a
// key the file sets from one it leaves out.
func readFileSettings(path string) (fileSettings, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return fileSettings{}, err
	}
	var doc struct {
		Region      any            `yaml:"region"`
		S3          map[string]any `yaml:"s3"`
		CostControl map[string]any `yaml:"cost_control"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return fileSettings{}, fmt.Errorf("parse %s: %w", path, err)
	}
	var own fileSettings
	own.region, _ = doc.Region.(string)
	own.storageClass, _ = doc.S3["storage_class"].(string)
	for k := range doc.S3 {
		if !slices.Contains(readS3Keys, k) {
			own.unread = append(own.unread, "s3."+k)
		}
	}
	if _, ok := doc.CostControl["auto_optimize"]; ok {
		own.unread = append(own.unread, "cost_control.auto_optimize") // read nowhere
	}
	slices.Sort(own.unread)
	return own, nil
}

// warnUnread tells w which keys the --config file at path sets that
// cargoship-cost doesn't read (#2400). It prints nothing when there are none.
func warnUnread(w io.Writer, path string, keys []string) {
	if len(keys) == 0 {
		return
	}
	_, _ = fmt.Fprintf(w, "Warning: %s sets %d key(s) cargoship-cost doesn't read, so they have no effect: %s\n",
		path, len(keys), strings.Join(keys, ", "))
}

// loadAWS is the run's AWS config. Its region is, in order: regionFlag;
// fileRegion, the --config file's own region; the SDK chain (AWS_REGION,
// AWS_DEFAULT_REGION, the profile's region); us-east-1. The returned Region
// is never empty. Before #2400, --region defaulted to us-east-1 and always
// won, so neither the file's region nor the environment's took effect.
func loadAWS(ctx context.Context, profile, regionFlag, fileRegion string) (aws.Config, error) {
	explicit := regionFlag
	if explicit == "" {
		explicit = fileRegion
	}
	cfg, err := cargoconfig.LoadAWSConfig(ctx, profile, explicit)
	if err != nil {
		return aws.Config{}, err
	}
	if cfg.Region == "" {
		cfg.Region = cargoconfig.DefaultRegion
	}
	return cfg, nil
}

// estimateClass is the storage class -command estimate prices:
// --storage-class; else the --config file's s3.storage_class; else STANDARD
// (#2400).
func estimateClass(flagClass, fileClass string) string {
	switch {
	case flagClass != "":
		return flagClass
	case fileClass != "":
		return fileClass
	}
	return string(cargoconfig.StorageClassStandard)
}

// runSetup is what main resolves from its flags and the --config file before
// it runs a command.
type runSetup struct {
	config       *cargoconfig.AWSConfig
	aws          aws.Config
	region       string // the region estimates and pricing use: loadAWS's
	storageClass string // the class an estimate prices: estimateClass's
}

// Exit codes of a run that can't be set up.
const (
	exitAWS   = 1 // the AWS config can't be loaded
	exitUsage = 2 // a --config file it can't use, as in cargoship (#1349, #1493)
)

// setupRun resolves the run's config from the flags and the --config file,
// and names the file's unread keys on stderr. A failure comes with its exit
// code.
func setupRun(ctx context.Context, stderr io.Writer) (*runSetup, int, error) {
	cfg, own, err := loadRunConfig(*configFile)
	if err != nil {
		return nil, exitUsage, err
	}
	warnUnread(stderr, *configFile, own.unread)
	if *awsProfile != "" {
		cfg.Profile = *awsProfile
	}
	awsCfg, err := loadAWS(ctx, cfg.Profile, *regionFlag, own.region)
	if err != nil {
		return nil, exitAWS, err
	}
	cfg.Region = awsCfg.Region
	return &runSetup{
		config:       cfg,
		aws:          awsCfg,
		region:       awsCfg.Region,
		storageClass: estimateClass(*storageClassFlag, own.storageClass),
	}, 0, nil
}
