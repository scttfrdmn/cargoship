package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/dustin/go-humanize"
	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/config"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

var (
	configFile             string
	configGenerate         bool
	configEdit             bool
	configValidate         bool
	configValidateDetailed bool
	configShow             bool
	configFormat           string
)

// NewConfigCmd creates the config management command
func NewConfigCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Manage CargoShip configuration",
		Long: `Manage CargoShip configuration files and settings.
		
CargoShip uses YAML configuration files to store settings for AWS, storage,
upload optimization, metrics, logging, and security. A setting comes from, in
order of precedence:

1. Command line flags (highest priority)
2. Configuration file
3. Built-in defaults (lowest priority)

No config key is read from the environment. For the region and the AWS
profile, AWS_REGION and AWS_PROFILE beat the file, as in the AWS CLI.

Give one of --generate, --validate (or --validate-detailed), --show and
--edit; two are a usage error (exit 2). --format goes with --show, and --file
with the others but --generate.

Configuration file locations (searched in order):
- ~/.cargoship.yaml
- ~/.config/cargoship/.cargoship.yaml
- ./.cargoship.yaml

Examples:
  # Generate example configuration file
  cargoship config --generate
  
  # Show current configuration
  cargoship config --show
  
  # Validate configuration file
  cargoship config --validate --file ~/.cargoship.yaml
  
  # Show configuration in JSON format
  cargoship config --show --format json`,
		Args: configArgs,
		RunE: runConfig,
	}

	cmd.Flags().StringVar(&configFile, "file", "", "Configuration file path")
	cmd.Flags().BoolVar(&configGenerate, "generate", false, "Generate example configuration file")
	cmd.Flags().BoolVar(&configEdit, "edit", false, "Edit configuration file with default editor")
	cmd.Flags().BoolVar(&configValidate, "validate", false, "Validate configuration file")
	cmd.Flags().BoolVar(&configValidateDetailed, "validate-detailed", false, "Validate configuration with AWS connectivity and bucket access checks")
	cmd.Flags().BoolVar(&configShow, "show", false, "Show current configuration")
	cmd.Flags().StringVar(&configFormat, "format", "yaml", "Output format (yaml, json)")

	return cmd
}

// configArgs refuses any argument (#1461): config takes flags only, and
// `config show` printed the help and exited 0, showing nothing. An argument
// that names a flag is pointed at it.
func configArgs(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	msg := fmt.Sprintf("unknown command %q for %q", args[0], cmd.CommandPath())
	if f := cmd.Flags().Lookup(args[0]); f != nil {
		msg += fmt.Sprintf("; did you mean --%s?", f.Name)
	}
	return fmt.Errorf("%w: %s", ErrUsage, msg)
}

func runConfig(cmd *cobra.Command, args []string) error {
	manager := config.NewManager()

	// Handle generate flag. #1651: it prints the example and reads no file,
	// so another mode or --file given with it was dropped without a word.
	if configGenerate {
		var set []string
		for _, f := range []string{"file", "validate", "validate-detailed", "show", "edit", "format"} {
			if cmd.Flags().Changed(f) {
				set = append(set, "--"+f)
			}
		}
		if len(set) > 0 {
			return fmt.Errorf("%w: --generate prints the example configuration and reads no file, so it can't be combined with %s; "+
				"run them separately", ErrUsage, strings.Join(set, ", "))
		}
		return generateConfig()
	}
	if err := oneConfigMode(cmd); err != nil { // #2213
		return err
	}

	// #1463: refused before the file is read; it exited 1.
	if configShow && configFormat != "json" && configFormat != "yaml" && configFormat != "yml" {
		return fmt.Errorf("%w: unsupported --format %q (use yaml or json)", ErrUsage, configFormat)
	}

	// Load configuration if file is specified or for validation/show
	if configFile != "" || configValidate || configValidateDetailed || configShow { // #1464: -detailed too
		if err := manager.LoadConfig(configFile); err != nil {
			if errors.Is(err, config.ErrUnsupportedConfigFormat) {
				return fmt.Errorf("%w: %w", ErrUsage, err)
			}
			return fmt.Errorf("failed to load config: %w", err)
		}
	}

	// Handle validate flags
	if configValidate || configValidateDetailed {
		return validateConfig(manager, configValidateDetailed)
	}

	// Handle show flag
	if configShow {
		return showConfig(manager)
	}

	// Handle edit flag
	if configEdit {
		return editConfig()
	}

	// Show help if no flags specified
	return cmd.Help()
}

// oneConfigMode refuses, as a usage error, two config modes, and a flag that
// goes with a mode not given (#2213), as --generate refuses (#1651): --validate
// --show validated and dropped the show, --validate --edit dropped the edit,
// and --format json with no --show printed the help and exited 0.
// --validate-detailed is --validate and more, so the two count as one.
func oneConfigMode(cmd *cobra.Command) error {
	var modes []string
	switch {
	case configValidateDetailed:
		modes = append(modes, "--validate-detailed")
	case configValidate:
		modes = append(modes, "--validate")
	}
	if configShow {
		modes = append(modes, "--show")
	}
	if configEdit {
		modes = append(modes, "--edit")
	}
	if len(modes) > 1 {
		return fmt.Errorf("%w: %s each choose what config does; give one", ErrUsage, strings.Join(modes, " and "))
	}
	if !configShow {
		if err := flagsApplyOnly(cmd, "with --show", "format"); err != nil {
			return err
		}
	}
	if len(modes) == 0 {
		return flagsApplyOnly(cmd, "with --validate, --validate-detailed, --show or --edit", "file")
	}
	return nil
}

func generateConfig() error {
	example := config.GenerateExampleConfig()

	// #998: the hint used to be `--generate > ~/.cargoship.yaml`, which
	// truncates an existing config before the example is written (the #891
	// class of loss). Point at a new file and at setup, which merges.
	fmt.Printf("# CargoShip Configuration Example\n")
	fmt.Printf("# Copy the keys you want into your config file, or run 'cargoship setup',\n")
	fmt.Printf("# which updates your config and keeps what it doesn't ask about.\n\n")
	fmt.Print(example)

	fmt.Printf("\n# To keep this example, save it to a NEW file:\n")
	fmt.Printf("#   cargoship config --generate > cargoship-example.yaml\n")
	fmt.Printf("# Don't redirect it onto an existing config: '>' empties the file first.\n")

	return nil
}

func validateConfig(manager *config.Manager, detailed bool) error {
	slog.Debug("Starting configuration validation", "detailed", detailed)

	cfg := manager.GetConfig()

	fmt.Println("╔══════════════════════════════════════════════════════════════╗")
	fmt.Println("║             Configuration Validation                         ║")
	fmt.Println("╚══════════════════════════════════════════════════════════════╝")
	fmt.Println()

	// Track validation errors and warnings
	var errors []string
	var warnings []string

	// Validate AWS Configuration
	fmt.Println("AWS Configuration:")
	if cfg.AWS.Region == "" {
		// #989: optional; commands use AWS_REGION / the profile, else the
		// bucket's own region.
		fmt.Println("  ℹ️  Region: Not set (commands use AWS_REGION / your profile, else the bucket's region)")
	} else {
		fmt.Printf("  ✅ Region: %s\n", cfg.AWS.Region)
	}

	if cfg.AWS.Profile != "" {
		fmt.Printf("  ℹ️  Profile: %s\n", cfg.AWS.Profile)
	}

	// Detailed validation: check AWS credentials
	if detailed {
		fmt.Print("  Testing AWS credentials... ")
		if err := verifyAWSConfig(cfg.AWS.Region, cfg.AWS.Profile); err != nil {
			errors = append(errors, fmt.Sprintf("AWS credentials validation failed: %v", err))
			fmt.Println("❌")
		} else {
			fmt.Println("✅")
		}
	}
	fmt.Println()

	// Validate Storage Configuration
	fmt.Println("Storage Configuration:")
	if cfg.Storage.DefaultBucket != "" {
		// #1464: not ✅, since no command reads the key (the key report below
		// lists it as unread). Only the access test here uses it.
		fmt.Printf("  ℹ️  Default Bucket: %s (no command reads it; --validate-detailed tests access to it)\n", cfg.Storage.DefaultBucket)

		// Detailed validation: check bucket access
		if detailed {
			fmt.Print("  Testing bucket access... ")
			if err := verifyS3BucketAccess(cfg.AWS.Region, cfg.AWS.Profile, cfg.Storage.DefaultBucket); err != nil {
				errors = append(errors, fmt.Sprintf("S3 bucket access validation failed: %v", err))
				fmt.Println("❌")
			} else {
				fmt.Println("✅")
			}
		}
	}

	// #1651: LoadConfig has refused a class the writers refuse
	// (validateStorageClassFlag) before this runs, so the class is shown as
	// the writers use it. This had its own list, with REDUCED_REDUNDANCY,
	// which every writer refuses.
	if sc := cfg.Storage.DefaultStorageClass; sc != "" {
		if class := cargoconfig.NormalizeStorageClass(sc); string(class) != sc {
			fmt.Printf("  ✅ Storage Class: %s (%s)\n", sc, class)
		} else {
			fmt.Printf("  ✅ Storage Class: %s\n", sc)
		}
	}

	fmt.Printf("  ✅ SSE Encryption: %t\n", cfg.Storage.SSEEncryption)
	fmt.Println()

	// Validate Upload Configuration. #1630: no command reads the upload,
	// metrics, logging or cargohold keys, so their lines are ℹ️ "(not read)",
	// not ✅, though their values are still checked. #2217: and each is
	// listed only when the file sets it. Every one was listed, defaults the
	// file never set included, each "(not read)". When the file's keys can't
	// be listed, every one is, so its value is still checked.
	settings, settingsErr := config.LoadFileSettings(configFile)
	sets := func(key string) bool {
		return settingsErr != nil || slices.Contains(settings.Unread, key)
	}
	var lines []string
	line := func(format string, a ...any) { lines = append(lines, fmt.Sprintf(format, a...)) }
	section := func(title string) {
		fmt.Println(title)
		if len(lines) == 0 {
			fmt.Println("  ℹ️  None set (no command reads these keys)")
		}
		for _, l := range lines {
			fmt.Println(l)
		}
		fmt.Println()
		lines = nil
	}

	if sets("upload.max_concurrency") {
		switch mc := cfg.Upload.MaxConcurrency; {
		case mc <= 0:
			errors = append(errors, "Max concurrency must be positive")
			line("  ❌ Max Concurrency: %d (invalid)", mc)
		case mc > 100:
			warnings = append(warnings, fmt.Sprintf("Max concurrency is very high (%d), may cause resource issues", mc))
			line("  ⚠️  Max Concurrency: %d (high)", mc)
		default:
			line("  ℹ️  Max Concurrency: %d (not read)", mc)
		}
	}

	// Validate chunk size
	if chunkSize := cfg.Upload.ChunkSize; sets("upload.chunk_size") {
		if chunkSize != "" {
			bytes, err := humanize.ParseBytes(chunkSize)
			if err != nil {
				errors = append(errors, fmt.Sprintf("Invalid chunk size: %s", chunkSize))
				line("  ❌ Chunk Size: %s (invalid)", chunkSize)
			} else if bytes < 5*1024*1024 {
				warnings = append(warnings, "Chunk size below S3 minimum (5MB) for multipart uploads")
				line("  ⚠️  Chunk Size: %s (below 5MB minimum)", chunkSize)
			} else {
				line("  ℹ️  Chunk Size: %s (not read)", chunkSize)
			}
		} else {
			// #1449: a note, not a warning; it was printed as ⚠️ and not counted,
			// so the summary said "Warnings: 0" under it.
			line("  ℹ️  Chunk Size: Not set (will use default)")
		}
	}

	if cfg.Upload.CompressionType != "" && sets("upload.compression_type") {
		validCompressions := []string{"gzip", "zstd", "none", "lz4", "brotli"}
		if !slices.Contains(validCompressions, cfg.Upload.CompressionType) {
			errors = append(errors, fmt.Sprintf("Invalid compression type: %s", cfg.Upload.CompressionType))
			line("  ❌ Compression: %s (invalid)", cfg.Upload.CompressionType)
		} else {
			line("  ℹ️  Compression: %s (not read)", cfg.Upload.CompressionType)
		}
	}

	if sets("upload.enable_adaptive_sizing") {
		line("  ℹ️  Adaptive Sizing: %t (not read)", cfg.Upload.EnableAdaptiveSizing)
	}
	section("Upload Configuration:")

	// Validate Metrics Configuration
	if sets("metrics.enabled") {
		line("  ℹ️  Enabled: %t (not read)", cfg.Metrics.Enabled)
	}
	if cfg.Metrics.Enabled {
		if cfg.Metrics.Namespace == "" {
			warnings = append(warnings, "Metrics enabled but namespace not set")
			line("  ⚠️  Namespace: Not set")
		} else if sets("metrics.namespace") {
			line("  ℹ️  Namespace: %s (not read)", cfg.Metrics.Namespace)
		}
	}
	section("Metrics Configuration:")

	// Validate Logging Configuration
	if level := cfg.Logging.Level; sets("logging.level") {
		validLogLevels := []string{"debug", "info", "warn", "error"}
		switch {
		case level == "":
			line("  ℹ️  Level: Not set (will use default)")
		case !slices.Contains(validLogLevels, level):
			errors = append(errors, fmt.Sprintf("Invalid log level: %s", level))
			line("  ❌ Level: %s (invalid)", level)
		default:
			line("  ℹ️  Level: %s (not read)", level)
		}
	}
	section("Logging Configuration:")

	// Validate the sharding configuration, the cargohold: section (Issue #101)
	if sets("cargohold.enable") {
		line("  ℹ️  Enabled: %t (not read)", cfg.CargoHold.Enable)
	}

	if sets("cargohold.shard_count") {
		if cfg.CargoHold.ShardCount < 1 || cfg.CargoHold.ShardCount > 100 {
			errors = append(errors, fmt.Sprintf("Invalid shard count: %d (must be 1-100)", cfg.CargoHold.ShardCount))
			line("  ❌ Shard Count: %d (invalid)", cfg.CargoHold.ShardCount)
		} else {
			line("  ℹ️  Shard Count: %d (not read)", cfg.CargoHold.ShardCount)
		}
	}

	// #316: single source of truth for the valid set, shared with the
	// --shard-strategy flag on upload and sync.
	if sets("cargohold.shard_strategy") {
		if pipeline.ValidateShardStrategy(cfg.CargoHold.ShardStrategy) != nil {
			errors = append(errors, fmt.Sprintf("Invalid shard strategy: %s", cfg.CargoHold.ShardStrategy))
			line("  ❌ Shard Strategy: %s (invalid)", cfg.CargoHold.ShardStrategy)
		} else {
			line("  ℹ️  Shard Strategy: %s (not read)", cfg.CargoHold.ShardStrategy)
		}
	}

	if sets("cargohold.compression_level") {
		if cfg.CargoHold.CompressionLevel < 1 || cfg.CargoHold.CompressionLevel > 22 {
			errors = append(errors, fmt.Sprintf("Invalid compression level: %d (must be 1-22)", cfg.CargoHold.CompressionLevel))
			line("  ❌ Compression Level: %d (invalid)", cfg.CargoHold.CompressionLevel)
		} else {
			line("  ℹ️  Compression Level: %d (not read)", cfg.CargoHold.CompressionLevel)
		}
	}
	section("Sharding Configuration (cargohold:):")

	// #989: which keys in the file are read. Unread ones are listed, not
	// refused: refusing them would break configs that worked before.
	// #1460: a value the other commands refuse (a boolean key that isn't
	// true or false, a bad contract price) is an error here too; it used to
	// be dropped, so the file validated while every command refused it.
	// #2330: a key every writer refuses, a budget (#1694) or a security policy
	// nothing enforces (#2318), is an error, exit 2. Each was a warning, and
	// the file validated.
	refused := 0
	if settingsErr == nil {
		printConfigKeyReport(os.Stdout, settings)
		budgets, policies := fileBudgetKeys(settings), filePolicyKeys(settings)
		refused = len(budgets) + len(policies)
		// #1630: each one is a warning, counted in the summary. They were
		// listed, then summed up as "Warnings: 0".
		for _, k := range settings.Unread {
			switch {
			case slices.Contains(policies, k):
				errors = append(errors, k+" sets a security policy CargoShip doesn't enforce, so "+writerCommands+
					" refuse to run with it: remove it from the file")
			case k == oldSetupPolicyKey && settings.OldDefaultStorageClasses: // #2318 review: warned, not refused
				warnings = append(warnings, oldDefaultStorageClassesNote(settings.Path))
			case slices.Contains(settings.InertPolicyKeys, k): // #2318 review: and a value that restricts nothing
				warnings = append(warnings, inertPolicyNote(settings.Path, []string{k}))
			default:
				warnings = append(warnings, k+" is set, but CargoShip doesn't read it (no effect)")
			}
		}
		for _, k := range settings.CostControl {
			if slices.Contains(budgets, k) {
				errors = append(errors, k+" sets a budget, which CargoShip doesn't read from the config file, so "+writerCommands+
					" refuse to run with it unless given --ignore-budget: set it in the budget store with 'cargoship budget set', "+
					"then remove it from the file")
				continue
			}
			warnings = append(warnings, k+" is set, but CargoShip doesn't read it (budgets live in the budget store)")
		}
		// #2318 review: and the two settings it passed that the writers
		// refuse with exit 2, each with the writers' own message:
		// require_encryption beside sse_encryption: false (requireEncryption),
		// and a budget_store_location that isn't absolute, ~/path or s3://
		// (gateBudgetStore, which every budget-checked command resolves
		// unless given --ignore-budget), unless CARGOSHIP_BUDGET_STORE
		// overrides it.
		if msg := encryptionConflict(settings); msg != "" {
			errors = append(errors, msg)
			refused++
		}
		// #2318 review round 3: the six-class default an older setup wrote
		// is a warning, which names GLACIER_IR (oldDefaultStorageClassesNote);
		// a storage.default_storage_class of GLACIER_IR beside it is an error,
		// since each writer that stores in it refuses (refuseOldDefaultClass).
		if sc := cargoconfig.NormalizeStorageClass(settings.StorageClass); settings.OldDefaultStorageClasses &&
			cargoconfig.IsValidStorageClass(sc) && !config.OldSetupListsClass(string(sc)) {
			errors = append(errors, fmt.Sprintf("storage.default_storage_class is %s, which %s, the six-class default an "+
				"older cargoship setup wrote, doesn't list, so upload, sync, create upload, migrate and ghostship run "+
				"refuse to store in it, unless given another --storage-class: remove %s from the file",
				sc, oldSetupPolicyKey, oldSetupPolicyKey))
			refused++
		}
		if settings.BudgetStore != "" {
			if _, err := configStoreSpec(settings.BudgetStore); err != nil {
				msg := fmt.Sprintf("%s in %s: %v", budgetStoreConfigKey, settings.Path, err)
				if os.Getenv(budgetStoreEnv) != "" {
					warnings = append(warnings, msg+" ("+budgetStoreEnv+" is set, so the budget-checked commands use it "+
						"instead; without it, they refuse to run)")
				} else {
					errors = append(errors, msg)
					refused++
				}
			}
		}
	} else {
		errors = append(errors, settingsErr.Error())
		fmt.Printf("❌ %v\n\n", settingsErr)
	}

	// Summary
	fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	fmt.Println("Validation Summary:")
	fmt.Printf("  Errors: %d\n", len(errors))
	fmt.Printf("  Warnings: %d\n", len(warnings))
	fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	fmt.Println()

	// Print errors
	if len(errors) > 0 {
		fmt.Println("❌ Errors:")
		for _, err := range errors {
			fmt.Printf("   • %s\n", err)
		}
		fmt.Println()
		if refused > 0 { // #2330: what the writers refuse with exit 2
			return fmt.Errorf("%w: configuration validation failed with %d error(s): %s has %d setting(s) that "+
				writerCommands+" refuse", ErrUsage, len(errors), settings.Path, refused)
		}
		return fmt.Errorf("configuration validation failed with %d error(s)", len(errors))
	}

	// Print warnings
	if len(warnings) > 0 {
		fmt.Println("⚠️  Warnings:")
		for _, warn := range warnings {
			fmt.Printf("   • %s\n", warn)
		}
		fmt.Println()
	}

	fmt.Println("✅ Configuration is valid!")
	if Verbose {
		slog.Info("Configuration validation completed successfully",
			"errors", len(errors),
			"warnings", len(warnings),
			"detailed", detailed)
	}

	return nil
}

func verifyAWSConfig(region, profile string) error {
	ctx := context.Background()

	slog.Debug("Verifying AWS configuration", "region", region, "profile", profile)

	cfg, err := loadAWSConfigForProfile(ctx, profile, region, "")
	if err != nil {
		return fmt.Errorf("failed to load AWS config: %w", err)
	}

	// Verify credentials by calling STS
	stsClient := sts.NewFromConfig(cfg)
	_, err = stsClient.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return fmt.Errorf("failed to verify credentials: %w", err)
	}

	return nil
}

func verifyS3BucketAccess(region, profile, bucket string) error {
	ctx := context.Background()

	slog.Debug("Verifying S3 bucket access", "bucket", bucket, "region", region)

	cfg, err := loadAWSConfigForProfile(ctx, profile, region, bucket)
	if err != nil {
		return fmt.Errorf("failed to load AWS config: %w", err)
	}

	// Try to head the bucket
	s3Client := newS3Client(cfg)
	_, err = s3Client.HeadBucket(ctx, &s3.HeadBucketInput{
		Bucket: aws.String(bucket),
	})
	if err != nil {
		return fmt.Errorf("failed to access bucket: %w", err)
	}

	return nil
}

func showConfig(manager *config.Manager) error {
	cfg := redactedConfig(manager.GetConfig())

	// #1460: this view coerces values (a quoted "true" prints as true) that
	// every other command refuses, so say so rather than look valid.
	if _, err := config.LoadFileSettings(configFile); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "Warning: other commands refuse this config file: %v\n", err)
	}

	switch configFormat {
	case "json":
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		return encoder.Encode(cfg)
	case "yaml", "yml":
		// #891: print, never write. This used to SaveConfig over the user's
		// file and read it back, deleting comments and every key the struct
		// doesn't model (including cost_control budgets).
		enc := yaml.NewEncoder(os.Stdout)
		enc.SetIndent(4)
		if err := enc.Encode(cfg); err != nil {
			return fmt.Errorf("failed to format config as YAML: %w", err)
		}
		return enc.Close()
	default:
		return fmt.Errorf("unsupported format: %s (use yaml or json)", configFormat)
	}
}

// redactedValue replaces a secret in config --show output.
const redactedValue = "[redacted]"

// secretKeyWords mark a config key whose value is a credential.
var secretKeyWords = []string{"secret", "token", "password", "passwd", "private_key", "api_key", "credential"}

// redactedConfig returns a copy of cfg for printing, with the value of every
// secret-like key replaced (#1042). config --show printed
// aws.secret_access_key and aws.session_token verbatim, into terminals, logs
// and support tickets.
func redactedConfig(cfg *config.Config) *config.Config {
	out := *cfg
	redactSecrets(reflect.ValueOf(&out).Elem())
	return &out
}

// redactSecrets replaces the non-empty string fields of struct v, and of the
// structs it holds by value, whose key looks like a credential. v must be
// addressable. Pointers are not followed, so the original is never changed.
func redactSecrets(v reflect.Value) {
	t := v.Type()
	for i := range v.NumField() {
		f := v.Field(i)
		switch f.Kind() {
		case reflect.Struct:
			redactSecrets(f)
		case reflect.String:
			if f.String() != "" && f.CanSet() && isSecretKey(t.Field(i)) {
				f.SetString(redactedValue)
			}
		}
	}
}

// isSecretKey reports whether a config field's key (its yaml name, or its Go
// name) looks like a credential.
func isSecretKey(f reflect.StructField) bool {
	name, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
	name = strings.ToLower(name + " " + f.Name)
	for _, w := range secretKeyWords {
		if strings.Contains(name, w) || strings.Contains(name, strings.ReplaceAll(w, "_", "")) {
			return true
		}
	}
	return false
}

// fallbackEditors are the editors config --edit tries, in order, when EDITOR
// and VISUAL are unset. Windows has notepad, which it always ships, first
// (#1464): with only the Unix editors, --edit failed on a stock Windows.
func fallbackEditors(goos string) []string {
	unix := []string{"nano", "vim", "vi", "emacs"}
	if goos == "windows" {
		return append([]string{"notepad"}, unix...)
	}
	return unix
}

func editConfig() error {
	// #982: edit the config in use (or --file), not always ~/.cargoship.yaml,
	// which would shadow a ~/.cargoship.yml or ~/.config/cargoship one.
	configPath, err := config.WriteTarget(configFile)
	if err != nil {
		return fmt.Errorf("%w: --file: %w", ErrUsage, err)
	}

	// Create config file if it doesn't exist
	if _, err := os.Stat(configPath); os.IsNotExist(err) {
		fmt.Printf("Creating new configuration file at %s\n", configPath)
		example := config.GenerateExampleConfig()
		if err := os.WriteFile(configPath, []byte(example), 0644); err != nil {
			return fmt.Errorf("failed to create config file: %w", err)
		}
	}

	// Get editor from environment
	editor := os.Getenv("EDITOR")
	if editor == "" {
		editor = os.Getenv("VISUAL")
	}
	if editor == "" {
		// Try common editors
		for _, e := range fallbackEditors(runtime.GOOS) {
			if _, err := exec.LookPath(e); err == nil {
				editor = e
				break
			}
		}
	}

	if editor == "" {
		return fmt.Errorf("no editor found. Set EDITOR or VISUAL environment variable")
	}

	fmt.Printf("Opening %s with %s...\n", configPath, editor)

	// Execute editor. The command is the user's own $EDITOR/$VISUAL, resolved
	// via exec.LookPath above, and the only argument is CargoShip's own config
	// path — the "taint" is the invoking user's environment, and they could run
	// the editor directly anyway.
	// #nosec G702,G204 -- launches the user's configured editor by design
	cmd := exec.Command(editor, configPath) // nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command -- launches user-configured  by design
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("editor failed: %w", err)
	}

	// Validate the edited configuration
	manager := config.NewManager()
	if err := manager.LoadConfig(configPath); err != nil {
		// #1045: this used to print the failure and exit 0, so a script (or a
		// user who missed the line) carried on with a config that can't load.
		return fmt.Errorf("the edited configuration %s is not valid, and was left as saved: %w (fix it, then run 'cargoship config --edit' or 'cargoship config --validate')",
			configPath, err)
	}

	fmt.Printf("✅ Configuration saved and validated successfully!\n")
	return nil
}

func init() {
	// This command will be added to root in root.go
}
