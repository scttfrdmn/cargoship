package cmd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	cargoshipConfig "github.com/scttfrdmn/cargoship/pkg/config"
)

var (
	setupNonInteractive bool
	setupOutputPath     string
	setupForce          bool
)

// Credential and bucket checks, as variables so tests can run setup without AWS.
var (
	setupVerifyCredentials = verifyAWSCredentials
	setupVerifyBucket      = verifyBucketAccess
)

// NewSetupCmd creates an interactive setup wizard for CargoShip
func NewSetupCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "setup",
		Args:  cobra.NoArgs,
		Short: "Interactive setup wizard for CargoShip configuration",
		Long: `Interactive setup wizard that guides you through CargoShip configuration.

This wizard will help you:
  • Choose an AWS region and profile (or leave them to AWS_REGION / AWS_PROFILE)
  • Verify your credentials and access to an S3 bucket
  • Choose a default storage class and KMS key for upload and sync
  • Test your configuration

It writes only the settings you choose, all of them keys CargoShip reads; an
empty answer leaves a setting unset (or, for an existing file, as it was).

The wizard writes the config file CargoShip reads: the first of
~/.cargoship.yaml, ~/.cargoship.yml, $XDG_CONFIG_HOME/cargoship/.cargoship.yaml
(or .yml) when XDG_CONFIG_HOME is set, ~/.config/cargoship/.cargoship.yaml (or
.yml) and ./.cargoship.yaml (or .yml) when you own it and no one else can write
to it,
else a new ~/.cargoship.yaml. A symlinked
config is updated through the link, but not one in the working directory, which
setup refuses to write. Nor does it write a new ~/.cargoship.yaml in place of a
./.cargoship.yaml the search skips: it exits 1, naming the file and why; name
the file to write with --output. If the file exists, its current values are
the defaults, setup asks before changing it (or needs --force), only the
settings it asks about are updated, and the previous file is kept as .bak. An
existing file that sets a key CargoShip doesn't read is refused, exit 2, as
every command refuses it, and left as it is: remove or rename the key first.

Examples:
  # Run interactive setup
  cargoship setup

  # Accept every default without prompting (needs --force to update an existing file)
  cargoship setup --non-interactive

  # Save configuration to custom location
  cargoship setup --output /path/to/config.yaml`,
		RunE: runSetup,
	}

	cmd.Flags().BoolVar(&setupNonInteractive, "non-interactive", false, "Accept every default without prompting (the existing file's values, if any)")
	cmd.Flags().StringVar(&setupOutputPath, "output", "", "Configuration file to write (default: the config file in use, else ~/.cargoship.yaml)")
	cmd.Flags().BoolVar(&setupForce, "force", false, "Update an existing configuration file without asking")

	return cmd
}

func runSetup(cmd *cobra.Command, args []string) error {
	return runSetupWith(os.Stdin, setupNonInteractive, setupForce, setupOutputPath)
}

// runSetupWith is the setup wizard reading answers from in.
//
// #909: setup used to start from DefaultConfig, never read the existing file,
// treat an empty answer or end of input as "yes", ignore --non-interactive, and
// rewrite the whole file. `cargoship setup --non-interactive </dev/null` exited 0
// having replaced the user's config with defaults, losing their region, profile,
// bucket, cost_control budgets and comments.
func runSetupWith(in io.Reader, nonInteractive, force bool, outputPath string) error {
	slog.Debug("Starting CargoShip setup wizard", "non-interactive", nonInteractive, "output-path", outputPath)

	// #982: the config in use (or --output), not always ~/.cargoship.yaml,
	// which would shadow a ~/.cargoship.yml or ~/.config/cargoship one.
	// #2709: read from the handle the search checked, and written only while
	// it holds what was read.
	configPath, current, err := cargoshipConfig.LoadWriteTarget(outputPath)
	switch {
	case errors.Is(err, cargoshipConfig.ErrLinkedConfig), errors.Is(err, cargoshipConfig.ErrSkippedConfig):
		return err // a link in the working directory, or a file there the search skips, not the flag (#2709 review)
	case err != nil:
		return fmt.Errorf("%w: --output: %w", ErrUsage, err)
	}

	termsafe.Println("╔══════════════════════════════════════════════════════════════╗")
	termsafe.Println("║         Welcome to CargoShip Configuration Setup!           ║")
	termsafe.Println("╚══════════════════════════════════════════════════════════════╝")
	termsafe.Println()
	termsafe.Println("This wizard will help you configure CargoShip for S3 uploads.")
	termsafe.Println()

	reader := bufio.NewReader(in)
	if nonInteractive {
		reader = bufio.NewReader(strings.NewReader("")) // every prompt takes its default
	}

	answers := setupAnswers{}
	existing := current != nil
	if existing {
		loaded, err := current.Settings()
		if err != nil {
			return fmt.Errorf("setup will not overwrite a configuration it can't read; fix or move it first: %w", err)
		}
		answers = setupAnswers{Region: loaded.Region, Profile: loaded.Profile,
			StorageClass: loaded.StorageClass, KMSKeyID: loaded.KMSKeyID}
		if !force {
			if nonInteractive {
				return fmt.Errorf("%s already exists; re-run with --force to update it "+
					"(setup changes only the settings it asks about and keeps a .bak copy)", configPath)
			}
			termsafe.Printf("%s already exists. Its current values are the defaults below; setup updates only\n", configPath)
			termsafe.Println("the settings it asks about, keeps everything else, and saves the old file as .bak.")
			if !confirmTyped(reader, "Type 'yes' to continue:") {
				return fmt.Errorf("setup cancelled; %s is unchanged", configPath)
			}
			termsafe.Println()
		}
	}

	// Step 1: AWS Configuration
	setupAWS(reader, &answers)

	// Step 2: S3 Storage Configuration
	setupStorage(reader, &answers)

	// Step 3: Test Configuration
	if err := testConfiguration(&answers); err != nil {
		termsafe.Printf("\n⚠️  Warning: Configuration test failed: %v\n", err)
		termsafe.Println("You can still save the configuration and fix issues later.")
		if !nonInteractive && !confirmDefault(reader, "Continue anyway?", true) {
			return fmt.Errorf("setup cancelled by user")
		}
	} else {
		termsafe.Println("\n✅ Configuration test passed!")
	}

	// Step 4: Save Configuration
	backup, err := saveConfiguration(&answers, configPath, current)
	if err != nil {
		return fmt.Errorf("failed to save configuration: %w", err)
	}

	termsafe.Println("\n╔══════════════════════════════════════════════════════════════╗")
	termsafe.Println("║              Setup Complete! 🎉                              ║")
	termsafe.Println("╚══════════════════════════════════════════════════════════════╝")
	termsafe.Printf("\nConfiguration saved to: %s\n", configPath)
	if backup != "" {
		termsafe.Printf("Previous configuration kept at: %s\n", backup)
	}
	termsafe.Println("\nNext steps:")
	termsafe.Println("  1. Test your setup:")
	termsafe.Println("     cargoship upload <file> s3://your-bucket/path")
	termsafe.Println("  2. View your configuration:")
	termsafe.Println("     cargoship config --show")
	termsafe.Println("  3. Edit configuration:")
	termsafe.Println("     cargoship config --edit")
	termsafe.Println()

	return nil
}

// setupAnswers are the settings setup asks about: the config keys CargoShip
// reads (#989). An empty field is unset and is not written, so a new config
// holds only what the user chose: no baked-in region (which would apply when
// AWS_REGION and the profile name none) or storage class, and no key that
// nothing reads (which would warn on every run).
type setupAnswers struct {
	Region       string // aws.region
	Profile      string // aws.profile
	StorageClass string // storage.default_storage_class
	KMSKeyID     string // storage.kms_key_id

	// bucket is checked for access but not saved: no command reads
	// storage.default_bucket; each names its bucket in its s3:// URL.
	bucket string
}

// setupStorageClasses are the choices for storage.default_storage_class.
var setupStorageClasses = []struct{ class, note string }{
	{"STANDARD", "frequent access; the commands' default"},
	{"INTELLIGENT_TIERING", "automatic cost optimization"},
	{"STANDARD_IA", "infrequent access"},
	{"GLACIER_IR", "archive with millisecond retrieval"},
	{"GLACIER", "long-term archive, restore before reading"},
	{"DEEP_ARCHIVE", "lowest cost, restore takes hours"},
}

// setupStorageClass reads a storage-class answer: a menu number or a class name.
func setupStorageClass(choice string) (string, bool) {
	for i, sc := range setupStorageClasses {
		if choice == strconv.Itoa(i+1) || strings.EqualFold(choice, sc.class) {
			return sc.class, true
		}
	}
	return "", false
}

// setupPrompt prints label with the current value as the default, or hint when
// there is none, and returns the answer: the typed value, else the current one.
func setupPrompt(reader *bufio.Reader, label, current, hint string) string {
	if current != "" {
		termsafe.Printf("%s [%s]: ", label, current)
	} else {
		termsafe.Printf("%s (%s): ", label, hint)
	}
	if v := readLine(reader); v != "" {
		return v
	}
	return current
}

func setupAWS(reader *bufio.Reader, a *setupAnswers) {
	slog.Debug("Starting AWS configuration step")

	termsafe.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	termsafe.Println("Step 1: AWS Configuration")
	termsafe.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	termsafe.Println()

	a.Region = setupPrompt(reader, "AWS Region", a.Region, "empty: AWS_REGION or your AWS profile's region")
	a.Profile = setupPrompt(reader, "AWS Profile", a.Profile, "empty: AWS_PROFILE, else the default credentials")

	// Verify AWS credentials
	termsafe.Println("\nVerifying AWS credentials...")
	slog.Debug("Attempting to verify AWS credentials", "region", a.Region, "profile", a.Profile)

	if err := setupVerifyCredentials(a.Region, a.Profile); err != nil {
		slog.Warn("AWS credential verification failed", "error", err)
		termsafe.Printf("⚠️  Warning: Could not verify AWS credentials: %v\n", err)
		termsafe.Println("You may need to configure AWS credentials before using CargoShip.")
		termsafe.Println("See: https://docs.aws.amazon.com/cli/latest/userguide/cli-configure-files.html")
	} else {
		slog.Info("AWS credentials verified successfully", "region", a.Region, "profile", a.Profile)
		termsafe.Println("✅ AWS credentials verified")
	}

	termsafe.Println()
}

// setupStorage asks for the storage settings. An empty answer keeps the current
// value, which for a new file is "unset".
func setupStorage(reader *bufio.Reader, a *setupAnswers) {
	slog.Debug("Starting S3 storage configuration step")

	termsafe.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	termsafe.Println("Step 2: S3 Storage Configuration")
	termsafe.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	termsafe.Println()

	// A bucket to check, not to save.
	termsafe.Print("S3 bucket to check access to (optional; not saved): ")
	if bucket := readLine(reader); bucket != "" {
		a.bucket = bucket
		termsafe.Println("\nVerifying bucket access...")
		if err := setupVerifyBucket(a.Region, a.Profile, bucket); err != nil {
			slog.Warn("S3 bucket verification failed", "error", err, "bucket", bucket)
			termsafe.Printf("⚠️  Warning: Could not access bucket: %v\n", err)
			termsafe.Println("Make sure the bucket exists and you have proper permissions.")
		} else {
			termsafe.Println("✅ Bucket access verified")
		}
	}

	// Default storage class
	termsafe.Println("\nDefault storage class for upload and sync:")
	for i, sc := range setupStorageClasses {
		termsafe.Printf("  %d. %s (%s)\n", i+1, sc.class, sc.note)
	}
	if a.StorageClass != "" {
		termsafe.Printf("Choose a default storage class [keep %s]: ", a.StorageClass)
	} else {
		termsafe.Print("Choose a default storage class (empty: none; the commands use STANDARD): ")
	}
	if choice := readLine(reader); choice != "" {
		if class, ok := setupStorageClass(choice); ok {
			a.StorageClass = class
		} else {
			termsafe.Printf("⚠️  %q is not one of the choices; the storage class is unchanged\n", choice)
		}
	}

	// SSE-KMS key
	a.KMSKeyID = setupPrompt(reader, "\nKMS key for SSE-KMS encryption (ID, ARN or alias)", a.KMSKeyID,
		"optional; empty: S3's default encryption")

	termsafe.Println()
}

func testConfiguration(a *setupAnswers) error {
	slog.Debug("Starting configuration validation step")

	termsafe.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	termsafe.Println("Step 3: Testing Configuration")
	termsafe.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	termsafe.Println()

	termsafe.Print("Testing AWS credentials... ")
	if err := setupVerifyCredentials(a.Region, a.Profile); err != nil {
		termsafe.Println("❌")
		slog.Error("AWS credentials test failed", "error", err)
		return err
	}
	termsafe.Println("✅")

	if a.bucket != "" {
		termsafe.Printf("Testing bucket access... ")
		if err := setupVerifyBucket(a.Region, a.Profile, a.bucket); err != nil {
			termsafe.Println("❌")
			slog.Error("S3 bucket access test failed", "error", err, "bucket", a.bucket)
			return err
		}
		termsafe.Println("✅")
	}
	return nil
}

// setupHeader starts a config file setup creates.
const setupHeader = "CargoShip configuration, written by 'cargoship setup'. It holds only keys\n" +
	"CargoShip reads; 'cargoship config --generate' shows them all."

// saveConfiguration writes the answers that are set into path, keeping
// everything else in an existing file, and returns the backup of the previous
// file ("" if new). current is the file setup read there, nil if new: it is
// written only while it holds what setup read (#2709).
func saveConfiguration(a *setupAnswers, path string, current *cargoshipConfig.ConfigFile) (string, error) {
	keys := map[string]string{}
	for key, value := range map[string]string{
		"aws.region":                    a.Region,
		"aws.profile":                   a.Profile,
		"storage.default_storage_class": a.StorageClass,
		"storage.kms_key_id":            a.KMSKeyID,
	} {
		if value != "" {
			keys[key] = value
		}
	}
	slog.Debug("Saving configuration", "path", path, "keys", len(keys))

	write := func() (string, error) { return cargoshipConfig.WriteNewConfigKeys(path, keys, setupHeader) }
	if current != nil {
		write = func() (string, error) { return current.WriteKeys(keys, setupHeader) }
	}
	backup, err := write()
	if err != nil {
		slog.Error("Failed to save configuration", "error", err, "path", path)
		return "", err
	}
	return backup, nil
}

// Helper functions

// readLine reads one answer. A last line without a newline still counts.
func readLine(reader *bufio.Reader) string {
	line, err := reader.ReadString('\n')
	if err != nil && line == "" {
		return ""
	}
	return strings.TrimSpace(line)
}

// confirmDefault asks a yes/no question whose empty answer is def.
func confirmDefault(reader *bufio.Reader, prompt string, def bool) bool {
	hint := "[y/N]"
	if def {
		hint = "[Y/n]"
	}
	termsafe.Print(prompt + " " + hint + " ")
	switch strings.ToLower(readLine(reader)) {
	case "":
		return def
	case "y", "yes":
		return true
	default:
		return false
	}
}

// confirmTyped asks for an explicit "yes". Anything else, including an empty
// answer or end of input, is no (#909: EOF used to count as yes).
func confirmTyped(reader *bufio.Reader, prompt string) bool {
	termsafe.Print(prompt + " ")
	return strings.ToLower(readLine(reader)) == "yes"
}

func verifyAWSCredentials(region, profile string) error {
	ctx := context.Background()

	slog.Debug("Verifying AWS credentials via STS GetCallerIdentity", "region", region, "profile", profile)

	cfg, err := loadAWSConfigForProfile(ctx, profile, region, "")
	if err != nil {
		slog.Error("Failed to load AWS config", "error", err)
		return fmt.Errorf("failed to load AWS config: %w", err)
	}

	// Try to get caller identity
	stsClient := sts.NewFromConfig(cfg)
	identity, err := stsClient.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		slog.Error("Failed to call STS GetCallerIdentity", "error", err)
		return fmt.Errorf("failed to verify AWS credentials: %w", err)
	}

	if Verbose && identity != nil {
		slog.Info("AWS identity verified",
			"account", *identity.Account,
			"user-id", *identity.UserId,
			"arn", *identity.Arn)
	}

	return nil
}

func verifyBucketAccess(region, profile, bucket string) error {
	ctx := context.Background()

	slog.Debug("Verifying S3 bucket access via HeadBucket", "bucket", bucket, "region", region, "profile", profile)

	cfg, err := loadAWSConfigForProfile(ctx, profile, region, bucket)
	if err != nil {
		slog.Error("Failed to load AWS config for S3", "error", err)
		return fmt.Errorf("failed to load AWS config: %w", err)
	}

	// Try to head the bucket
	s3Client := newS3Client(cfg)
	output, err := s3Client.HeadBucket(ctx, &s3.HeadBucketInput{
		Bucket: &bucket,
	})
	if err != nil {
		slog.Error("Failed to call S3 HeadBucket", "error", err, "bucket", bucket)
		return fmt.Errorf("failed to access bucket: %w", err)
	}

	if Verbose && output != nil {
		slog.Info("S3 bucket access verified", "bucket", bucket, "region", region)
	}

	return nil
}

func init() {
	// This command will be added to root in root.go
}
