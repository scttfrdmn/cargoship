package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/config"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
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
- $XDG_CONFIG_HOME/cargoship/.cargoship.yaml, when XDG_CONFIG_HOME is set
- ~/.config/cargoship/.cargoship.yaml
- ./.cargoship.yaml, only when you own it and no one else can write to it, and
  it has no other hard link; a symbolic link there only when you own the link,
  and --edit refuses to open one, or a new ~/.cargoship.yaml in place of one
  the search skips (name that with --file)

--edit runs your editor on the file itself, and checks it once the editor
exits. It resolves the path as the system does, link by link, and refuses,
and exits 1, when others can create entries, /tmp included, sticky or not, in
the directory the file ends in, or in a directory that holds a link the path
resolves through, the file's or a directory's: a link made or changed there
while the editor runs can send its save into another of your files. Move the
file to a directory only you can write to and edit it there, or open it in
your editor yourself. The directories above those are checked too: one others
can write to that isn't sticky is refused, as they can move the directory
below it aside while the editor runs and put one of theirs in its place; a
sticky one, such as /tmp, is accepted. Only the directory the file ends in
and those that hold a link are refused when sticky, or when a group that
isn't yours can write to them. A path it can't resolve, as one through a
loop of links or a directory you can't search is, is refused with what
failed.

Limits: directories are checked by their mode and owner, not their ACLs:
macOS doesn't show an ACL entry in the mode at all, and Linux shows a named
user's only through the group bits. A directory above those that another
user than you or root owns isn't checked, though that user can rename the
entries in it, nor is one its group can write to, on any platform. On
Windows none is checked. Editing a private copy and writing it back, as
sudoedit does, would close these
(https://github.com/scttfrdmn/cargoship/issues/2803).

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
		// #2893: a mode set to false (--show=false) asks for nothing, so it
		// isn't refused (#2708); it was, exit 2.
		names := append([]string{"file"}, askingFlags(cmd, "validate", "validate-detailed", "show", "edit")...)
		var set []string
		for _, f := range append(names, "format") {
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

	// Handle validate flags. #2616: they read the file as the commands do, so
	// they don't load it here: LoadConfig's own decode and checks refused
	// files the commands take and passed ones they refuse.
	if configValidate || configValidateDetailed {
		return validateConfig(manager, configValidateDetailed)
	}

	// #2616 review: --show reads the file as --validate does
	// (readShownConfig), and --edit reads nothing before the editor opens.
	// Both loaded it with LoadConfig, whose checks of keys no command reads
	// (Manager.validateConfig) failed them, exit 1, on a value --validate
	// warned of: a logging.level of loud. --edit then never opened the
	// editor on the file it was run to fix.
	if configShow {
		shown, err := readShownConfig(manager)
		if err != nil {
			return err
		}
		return showConfig(shown)
	}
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
	termsafe.Printf("# CargoShip Configuration Example\n")
	termsafe.Printf("# Copy the keys you want into your config file, or run 'cargoship setup',\n")
	termsafe.Printf("# which updates your config and keeps what it doesn't ask about.\n\n")
	termsafe.Print(example)

	termsafe.Printf("\n# To keep this example, save it to a NEW file:\n")
	termsafe.Printf("#   cargoship config --generate > cargoship-example.yaml\n")
	termsafe.Printf("# Don't redirect it onto an existing config: '>' empties the file first.\n")

	return nil
}

// regionEndpointSet reports whether an S3 endpoint is set for the AWS
// profile the commands take with settings (s3EndpointSet, #2708).
func regionEndpointSet(settings *config.FileSettings) bool {
	cfg, _ := endpointConfig(fileProfile(settings))
	return s3EndpointSet(cfg)
}

// regionShadow says what sets the region the commands take before
// settings' aws.region, "AWS_REGION sets \"us-west-2\"", or is "" when
// nothing does (#2708 review): the SDK chain, AWS_REGION, then
// AWS_DEFAULT_REGION, then the profile's region, beats the config file
// (loadAWSConfig). --region beats them all, but config --validate has none.
func regionShadow(settings *config.FileSettings) string {
	cfg, source := endpointConfig(fileProfile(settings))
	if source != cargoconfig.RegionFromSDK {
		return ""
	}
	for _, v := range []string{"AWS_REGION", "AWS_DEFAULT_REGION"} {
		if os.Getenv(v) != "" {
			return fmt.Sprintf("%s sets %q", v, cfg.Region)
		}
	}
	return fmt.Sprintf("the AWS profile sets %q", cfg.Region)
}

// validateConfig is config --validate: it checks the config file as the
// commands check it, and refuses, exit 2, exactly the files one of them
// refuses to run with (#2616). It used LoadConfig's own decode and checks,
// which passed a magika.timeout of 0s that every command refuses, failed
// with no report, exit 1, on a security.require_encryption: yes that they
// read and enforce, and failed values of keys no command reads.
func validateConfig(manager *config.Manager, detailed bool) error {
	slog.Debug("Starting configuration validation", "detailed", detailed)

	termsafe.Println("╔══════════════════════════════════════════════════════════════╗")
	termsafe.Println("║             Configuration Validation                         ║")
	termsafe.Println("╚══════════════════════════════════════════════════════════════╝")
	termsafe.Println()

	// Track validation errors and warnings
	var errors []string
	var warnings []string

	// #2897: each config file the search found and didn't read is a counted
	// warning, named with why. A ./.cargoship.yaml it skipped (#2709) was
	// said of on stderr alone, and the report said "Warnings: 0" and that the
	// configuration is valid, though nothing checked the file and none of its
	// settings apply. Review round 1: before the check below, whose refusal
	// returned first, so a skip was neither named nor counted when the file
	// read in its place was refused. A search that fails, or a file it
	// can't read, is reported by that check.
	search, searchErr := config.LoadConfigSearch(configFile)
	var skipped []string
	termsafe.Println("Config File:")
	for _, p := range search.PassedOver {
		warnings = append(warnings, p.Warning)
		if p.Skipped {
			skipped = append(skipped, p.Path)
			termsafe.Printf("  ⚠️  Skipped: %s (none of its settings apply)\n", p.Path)
		} else {
			termsafe.Printf("  ⚠️  Ignored: %s (none of its settings apply)\n", p.Path)
		}
	}
	read := ""
	switch {
	case searchErr != nil, search.File != nil && search.File.Err != nil:
	case search.File != nil:
		read = search.File.Path
		if abs, err := filepath.Abs(read); err == nil {
			read = abs
		}
		termsafe.Printf("  ℹ️  Read: %s\n", read)
	default:
		termsafe.Println("  ℹ️  None read (the commands use their defaults)")
	}
	termsafe.Println()

	// #2616: first, the check every other command makes of the file
	// (refuseUnreadableConfig): the settings, as ReadFileSettings reads them,
	// and the magika section, as the upload commands read it.
	if err := config.CheckConfigFile(configFile); err != nil {
		return validationRefused(err, warnings, "; "+refusedBy(configFile))
	}
	settings, settingsErr := config.LoadFileSettings(configFile)
	if settingsErr != nil { // CheckConfigFile read it; only a file changed since can fail
		return validationRefused(settingsErr, warnings, "")
	}

	// The values shown of keys no command reads. #2616: a value that can't be
	// decoded keeps its default and is a warning; the keys the commands read
	// were decoded above, as they decode them.
	if err := manager.ReadConfig(configFile); err != nil {
		warnings = append(warnings, fmt.Sprintf("%v; no command reads the keys named, so their values have no effect", err))
	}
	cfg := manager.GetConfig()

	// Validate AWS Configuration
	termsafe.Println("AWS Configuration:")
	switch {
	case settings.Region == "":
		// #989: optional; commands use AWS_REGION / the profile, else the
		// bucket's own region.
		termsafe.Println("  ℹ️  Region: Not set (commands use AWS_REGION / your profile, else the bucket's region)")
	case !cargoconfig.IsRegionName(settings.Region) && !regionEndpointSet(settings):
		// #2708: as a command that takes its region from the file warns of
		// it (warnRegionShape). #2708 review: a warning, as the commands
		// run with it, and one that says when the region the commands take
		// is another (regionShadow). An unquoted number or boolean, which
		// they refuse, was refused above (CheckConfigFile).
		why := fmt.Sprintf("aws.region %q isn't %s", settings.Region, regionShapeHelp)
		note := "not an AWS Region's name"
		if by := regionShadow(settings); by != "" {
			why += "; commands don't use it now, as " + by
			note += "; unused, as " + by
		}
		warnings = append(warnings, why)
		termsafe.Printf("  ⚠️  Region: %s (%s)\n", settings.Region, note)
	default:
		termsafe.Printf("  ✅ Region: %s\n", settings.Region)
	}

	if settings.Profile != "" {
		termsafe.Printf("  ℹ️  Profile: %s\n", settings.Profile)
	}

	// Detailed validation: check AWS credentials
	if detailed {
		termsafe.Print("  Testing AWS credentials... ")
		if err := verifyAWSConfig(settings.Region, settings.Profile); err != nil {
			errors = append(errors, fmt.Sprintf("AWS credentials validation failed: %v", err))
			termsafe.Println("❌")
		} else {
			termsafe.Println("✅")
		}
	}
	termsafe.Println()

	// Validate Storage Configuration
	termsafe.Println("Storage Configuration:")
	if cfg.Storage.DefaultBucket != "" {
		// #1464: not ✅, since no command reads the key (the key report below
		// lists it as unread). Only the access test here uses it.
		termsafe.Printf("  ℹ️  Default Bucket: %s (no command reads it; --validate-detailed tests access to it)\n", cfg.Storage.DefaultBucket)

		// Detailed validation: check bucket access
		if detailed {
			termsafe.Print("  Testing bucket access... ")
			if err := verifyS3BucketAccess(settings.Region, settings.Profile, cfg.Storage.DefaultBucket); err != nil {
				errors = append(errors, fmt.Sprintf("S3 bucket access validation failed: %v", err))
				termsafe.Println("❌")
			} else {
				termsafe.Println("✅")
			}
		}
	}

	// #1651: the class as the writers read it (validateStorageClassFlag).
	// This had its own list, with REDUCED_REDUNDANCY, which every writer
	// refuses. #2616: and one they refuse is refused here, exit 2, as they
	// refuse it (writerStorageClass); LoadConfig refused it, exit 1, before
	// the report.
	refused := 0
	if sc := cfg.Storage.DefaultStorageClass; settings.StorageClass != "" {
		if sc == "" {
			sc = settings.StorageClass
		}
		if class, err := validateStorageClassFlag(sc); err != nil {
			errors = append(errors, fmt.Sprintf("storage.default_storage_class %q is not a storage class (STANDARD, STANDARD_IA, "+
				"ONEZONE_IA, INTELLIGENT_TIERING, GLACIER, GLACIER_IR or DEEP_ARCHIVE), so upload, sync, create upload, "+
				"migrate and ghostship run refuse to run with it unless given --storage-class: fix it", sc))
			refused++
			termsafe.Printf("  ❌ Storage Class: %s (invalid)\n", sc)
		} else if class != sc {
			termsafe.Printf("  ✅ Storage Class: %s (%s)\n", sc, class)
		} else {
			termsafe.Printf("  ✅ Storage Class: %s\n", sc)
		}
	}

	termsafe.Printf("  ✅ SSE Encryption: %t\n", !settings.SSEDisabled)
	termsafe.Println()

	// Validate Upload Configuration. #1630: no command reads the upload,
	// metrics, logging or cargohold keys, so their lines are ℹ️ "(not read)",
	// not ✅, though their values are still checked. #2217: and each is
	// listed only when the file sets it. Every one was listed, defaults the
	// file never set included, each "(not read)". #2616: a value that isn't
	// valid is a warning, ⚠️, not an error: no command reads it, so none
	// refuses it.
	sets := func(key string) bool { return slices.Contains(settings.Unread, key) }
	unreadInvalid := func(key, msg string) {
		warnings = append(warnings, msg+" ("+key+" is not read, so it has no effect)")
	}
	var lines []string
	line := func(format string, a ...any) { lines = append(lines, fmt.Sprintf(format, a...)) }
	section := func(title string) {
		termsafe.Println(title)
		if len(lines) == 0 {
			termsafe.Println("  ℹ️  None set (no command reads these keys)")
		}
		for _, l := range lines {
			termsafe.Println(l)
		}
		termsafe.Println()
		lines = nil
	}

	if sets("upload.max_concurrency") {
		switch mc := cfg.Upload.MaxConcurrency; {
		case mc <= 0:
			unreadInvalid("upload.max_concurrency", "Max concurrency must be positive")
			line("  ⚠️  Max Concurrency: %d (invalid, not read)", mc)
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
				unreadInvalid("upload.chunk_size", fmt.Sprintf("Invalid chunk size: %s", chunkSize))
				line("  ⚠️  Chunk Size: %s (invalid, not read)", chunkSize)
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
			unreadInvalid("upload.compression_type", fmt.Sprintf("Invalid compression type: %s", cfg.Upload.CompressionType))
			line("  ⚠️  Compression: %s (invalid, not read)", cfg.Upload.CompressionType)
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
			unreadInvalid("logging.level", fmt.Sprintf("Invalid log level: %s", level))
			line("  ⚠️  Level: %s (invalid, not read)", level)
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
			unreadInvalid("cargohold.shard_count", fmt.Sprintf("Invalid shard count: %d (must be 1-100)", cfg.CargoHold.ShardCount))
			line("  ⚠️  Shard Count: %d (invalid, not read)", cfg.CargoHold.ShardCount)
		} else {
			line("  ℹ️  Shard Count: %d (not read)", cfg.CargoHold.ShardCount)
		}
	}

	// #316: single source of truth for the valid set, shared with the
	// --shard-strategy flag on upload and sync.
	if sets("cargohold.shard_strategy") {
		if pipeline.ValidateShardStrategy(cfg.CargoHold.ShardStrategy) != nil {
			unreadInvalid("cargohold.shard_strategy", fmt.Sprintf("Invalid shard strategy: %s", cfg.CargoHold.ShardStrategy))
			line("  ⚠️  Shard Strategy: %s (invalid, not read)", cfg.CargoHold.ShardStrategy)
		} else {
			line("  ℹ️  Shard Strategy: %s (not read)", cfg.CargoHold.ShardStrategy)
		}
	}

	if sets("cargohold.compression_level") {
		if cfg.CargoHold.CompressionLevel < 1 || cfg.CargoHold.CompressionLevel > 22 {
			unreadInvalid("cargohold.compression_level", fmt.Sprintf("Invalid compression level: %d (must be 1-22)", cfg.CargoHold.CompressionLevel))
			line("  ⚠️  Compression Level: %d (invalid, not read)", cfg.CargoHold.CompressionLevel)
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
	{
		printConfigKeyReport(termsafe.Stdout(), settings)
		budgets, policies := fileBudgetKeys(settings), filePolicyKeys(settings)
		refused += len(budgets) + len(policies)
		// #1630: each one is a warning, counted in the summary. They were
		// listed, then summed up as "Warnings: 0".
		noted := map[string]bool{} // #3048 review: each merged-in key once
		for _, k := range settings.Unread {
			note := mergedInNote(settings, k)
			switch {
			case note != "":
				if !noted[note] {
					warnings = append(warnings, note)
				}
				noted[note] = true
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
			if note := mergedInNote(settings, k); note != "" && !slices.Contains(budgets, k) {
				if !noted[note] {
					warnings = append(warnings, note)
				}
				noted[note] = true
				continue
			}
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
		// #2618: and the upload history's path, by the rule of the commands
		// that use it (uploadHistoryLocation): cost history refuses a
		// relative one, and upload records no history. It was never checked.
		if _, err := uploadHistoryLocation(settings); err != nil {
			msg := err.Error() + " (cost history refuses to run with it, and upload records no history)"
			if os.Getenv(cost.UploadHistoryEnv) != "" {
				warnings = append(warnings, err.Error()+" ("+cost.UploadHistoryEnv+" is set, so the commands use it instead)")
			} else {
				errors = append(errors, msg)
				refused++
			}
		}
	}

	printValidationSummary(errors, warnings)
	if len(errors) > 0 {
		if refused > 0 { // #2330: what the commands refuse with exit 2
			return fmt.Errorf("%w: configuration validation failed with %d error(s): %s has %d setting(s) that "+
				"commands refuse to run with", ErrUsage, len(errors), settings.Path, refused)
		}
		return fmt.Errorf("configuration validation failed with %d error(s)", len(errors))
	}

	// #2897: not "valid" when the file the search would have read was
	// skipped: nothing checked it. The commands run without it, so this is
	// a warning, exit 0, not a refusal.
	switch {
	case len(skipped) > 0:
		was, it, its, warning := "was", "it", "its", "warning"
		if len(skipped) > 1 {
			was, it, its, warning = "were", "they", "their", "warnings"
		}
		in := "no config file is read in its place, so the commands use their defaults"
		if read != "" {
			in = "the checks above are of " + read + ", read in its place"
		}
		termsafe.Printf("⚠️  %s %s skipped, so %s %s not checked and none of %s settings apply (see the %s above); %s\n",
			strings.Join(skipped, " and "), was, it, was, its, warning, in)
	default:
		termsafe.Println("✅ Configuration is valid!")
	}
	if Verbose {
		slog.Info("Configuration validation completed successfully",
			"errors", len(errors),
			"warnings", len(warnings),
			"detailed", detailed)
	}

	return nil
}

// validationRefused reports err, why config --validate refuses the config
// file, with the warnings so far, and returns the refusal, with then after
// it: a usage error, exit 2, unless it is the format floor's refusal
// (#3166), which exits 1, as every command's refusal of the file does.
func validationRefused(err error, warnings []string, then string) error {
	termsafe.Printf("❌ %v\n\n", err)
	printValidationSummary([]string{err.Error()}, warnings)
	if floor.Refused(err) {
		return fmt.Errorf("configuration validation failed: %w%s", err, then)
	}
	return fmt.Errorf("%w: configuration validation failed: %w%s", ErrUsage, err, then)
}

// printValidationSummary prints config --validate's summary: the count of
// errors and warnings, then each error, or each warning when there is none.
func printValidationSummary(errors, warnings []string) {
	termsafe.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	termsafe.Println("Validation Summary:")
	termsafe.Printf("  Errors: %d\n", len(errors))
	termsafe.Printf("  Warnings: %d\n", len(warnings))
	termsafe.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	termsafe.Println()

	title, list := "⚠️  Warnings:", warnings
	if len(errors) > 0 {
		title, list = "❌ Errors:", errors
	}
	if len(list) == 0 {
		return
	}
	termsafe.Println(title)
	for _, s := range list {
		termsafe.Printf("   • %s\n", s)
	}
	termsafe.Println()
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

// refusedBy says which commands refuse to run with file, a config file
// CheckConfigFile refused: every command but config --edit, for the file
// their search finds (file "", or file names it); config alone, for a
// --file they don't read (#3027), which no other command reads.
func refusedBy(file string) string {
	if file == "" || isFoundConfigFile(file) {
		return "every command but config --edit refuses to run with it"
	}
	return "only config refuses --file " + file + ": no other command reads --file"
}

// isFoundConfigFile reports whether path is the config file the commands
// read, the one their search finds.
func isFoundConfigFile(path string) bool {
	s, err := config.LoadConfigSearch("")
	if err != nil || s.File == nil {
		return false
	}
	a, aerr := os.Stat(path)
	b, berr := os.Stat(s.File.Path)
	return aerr == nil && berr == nil && os.SameFile(a, b)
}

// readShownConfig reads the file in use (or --file) for --show, as the
// commands read it (#2896), and as --validate reads it (#2616 review). A file
// every other command refuses (CheckConfigFile) is refused, exit 2, as
// --validate refuses it, or exit 1 for the format floor's refusal (#3166);
// #1460 showed such a file with a warning that the commands refuse it, and
// LoadConfig failed on some, exit 1. A value of a key no command reads that
// doesn't decode is a warning on stderr, as --validate
// warns of it.
func readShownConfig(manager *config.Manager) (shownConfig, error) {
	if err := config.CheckConfigFile(configFile); err != nil {
		edit, validate := "cargoship config --edit", "cargoship config --validate"
		if configFile != "" {
			edit, validate = edit+" --file "+configFile, validate+" --file "+configFile
		}
		if floor.Refused(err) { // #3166: exit 1, as every command's refusal of the file
			return shownConfig{}, fmt.Errorf("%w; %s", err, refusedBy(configFile))
		}
		return shownConfig{}, fmt.Errorf("%w: %w; %s: fix it ('%s' opens it), and see '%s'", ErrUsage, err,
			refusedBy(configFile), edit, validate)
	}
	settings, err := config.LoadFileSettings(configFile)
	if err != nil { // CheckConfigFile read it, so this doesn't happen
		return shownConfig{}, fmt.Errorf("%w: %w", ErrUsage, err)
	}
	if err := manager.ReadConfig(configFile); err != nil {
		_, _ = fmt.Fprintf(termsafe.Stderr(), "Warning: %v; no command reads the keys named, so their values have no "+
			"effect\n", err)
	}
	return newShownConfig(settings, manager.GetConfig().Magika), nil
}

// shownConfig is what config --show prints (#2896): each key the commands
// read from the config file (config.ReadKeys), under the file's own key
// names, with the value they take from it, or its default when the file
// doesn't set it. It printed the whole of config.Config: no cost_control key,
// though four are read, 27 keys that nothing reads, and, with --format json,
// Go's field names (AWS, DefaultStorageClass) for the file's.
type shownConfig struct {
	AWS         shownAWS         `yaml:"aws" json:"aws"`
	Storage     shownStorage     `yaml:"storage" json:"storage"`
	Security    shownSecurity    `yaml:"security" json:"security"`
	Magika      shownMagika      `yaml:"magika" json:"magika"`
	CostControl shownCostControl `yaml:"cost_control" json:"cost_control"`
}

// shownAWS is config --show's aws section. "" is unset: the commands take
// the region and the profile from AWS's own chain.
type shownAWS struct {
	Region  string `yaml:"region" json:"region"`
	Profile string `yaml:"profile" json:"profile"`
}

// shownStorage is config --show's storage section. A default_storage_class
// of "" is unset: the writers' --storage-class default, STANDARD, applies.
type shownStorage struct {
	DefaultStorageClass string `yaml:"default_storage_class" json:"default_storage_class"`
	KMSKeyID            string `yaml:"kms_key_id" json:"kms_key_id"`
	SSEEncryption       bool   `yaml:"sse_encryption" json:"sse_encryption"`
}

// shownSecurity is config --show's security section.
type shownSecurity struct {
	RequireEncryption bool `yaml:"require_encryption" json:"require_encryption"`
}

// shownMagika is config --show's magika section: config.MagikaConfig, field
// for field, so a field added there and not here doesn't build
// (newShownConfig converts one to the other).
type shownMagika struct {
	Enabled       bool   `yaml:"enabled" json:"enabled"`
	BinaryPath    string `yaml:"binary_path" json:"binary_path"`
	BatchSize     int    `yaml:"batch_size" json:"batch_size"`
	Timeout       string `yaml:"timeout" json:"timeout"`
	EnableCache   bool   `yaml:"enable_cache" json:"enable_cache"`
	UseMimeType   bool   `yaml:"use_mime_type" json:"use_mime_type"`
	IncludeScores bool   `yaml:"include_scores" json:"include_scores"`
}

// shownCostControl is config --show's cost_control section: the keys of it
// that are read. UploadHistoryLocation is false, true (the default history
// file) or the history file's path, as the key takes them.
type shownCostControl struct {
	BudgetStoreLocation   string       `yaml:"budget_store_location" json:"budget_store_location"`
	RequireLivePricing    bool         `yaml:"require_live_pricing" json:"require_live_pricing"`
	UploadHistoryLocation any          `yaml:"upload_history_location" json:"upload_history_location"`
	Pricing               shownPricing `yaml:"pricing" json:"pricing"`
}

// shownPricing is config --show's cost_control.pricing section, the
// contract pricing. A nil egress_waiver is none.
type shownPricing struct {
	Discounts      []cargoconfig.Discount                                 `yaml:"discounts" json:"discounts"`
	PriceOverrides map[cargoconfig.StorageClass]cargoconfig.PriceOverride `yaml:"price_overrides" json:"price_overrides"`
	EgressWaiver   *cargoconfig.EgressWaiver                              `yaml:"egress_waiver" json:"egress_waiver"`
}

// shownMagikaOf is config --show's view of m: its batch_size as the
// detector uses it, the default below 1 (#3027).
func shownMagikaOf(m config.MagikaConfig) shownMagika {
	shown := shownMagika(m)
	shown.BatchSize = m.EffectiveBatchSize()
	return shown
}

// newShownConfig is config --show's view of s, the file's settings as the
// commands read them, and m, its magika section as the upload commands read
// it.
func newShownConfig(s *config.FileSettings, m config.MagikaConfig) shownConfig {
	var history any = s.UploadHistory
	switch s.UploadHistory {
	case "":
		history = false
	case "1", "true": // uploadHistoryLocation's default file
		history = true
	}
	pricing := shownPricing{
		Discounts:      s.Pricing.Discounts,
		PriceOverrides: s.Pricing.PriceOverrides,
		EgressWaiver:   s.Pricing.EgressWaiver,
	}
	if pricing.Discounts == nil {
		pricing.Discounts = []cargoconfig.Discount{}
	}
	if pricing.PriceOverrides == nil {
		pricing.PriceOverrides = map[cargoconfig.StorageClass]cargoconfig.PriceOverride{}
	}
	// The class as the writers take it (writerStorageClass): standard-ia is
	// STANDARD_IA. One they refuse is shown as the file gives it.
	class := s.StorageClass
	if c, err := validateStorageClassFlag(class); class != "" && err == nil {
		class = c
	}
	return shownConfig{
		AWS: shownAWS{Region: s.Region, Profile: s.Profile},
		Storage: shownStorage{
			DefaultStorageClass: class,
			KMSKeyID:            s.KMSKeyID,
			SSEEncryption:       !s.SSEDisabled,
		},
		Security: shownSecurity{RequireEncryption: s.RequireEncryption},
		Magika:   shownMagikaOf(m),
		CostControl: shownCostControl{
			BudgetStoreLocation:   s.BudgetStore,
			RequireLivePricing:    s.RequireLivePricing,
			UploadHistoryLocation: history,
			Pricing:               pricing,
		},
	}
}

// showConfig prints shown in --format. #2896: no key a command reads from
// the file is a credential, so none is redacted (#1042 redacted
// aws.secret_access_key and aws.session_token, which nothing reads, and
// which --show no longer prints).
func showConfig(shown shownConfig) error {
	switch configFormat {
	case "json":
		encoder := json.NewEncoder(termsafe.Stdout())
		encoder.SetIndent("", "  ")
		return encoder.Encode(shown)
	case "yaml", "yml":
		// #891: print, never write. This used to SaveConfig over the user's
		// file and read it back, deleting comments and every key the struct
		// doesn't model (including cost_control budgets).
		enc := yaml.NewEncoder(termsafe.Stdout())
		enc.SetIndent(4)
		if err := enc.Encode(shown); err != nil {
			return fmt.Errorf("failed to format config as YAML: %w", err)
		}
		return enc.Close()
	default:
		return fmt.Errorf("unsupported format: %s (use yaml or json)", configFormat)
	}
}

// configEditor is the editor config --edit runs, as a command line: VISUAL,
// else EDITOR, or "" for neither (#2892). EDITOR was read first, the reverse
// of git, crontab and sudoedit.
func configEditor() string {
	for _, v := range []string{"VISUAL", "EDITOR"} {
		if e := strings.TrimSpace(os.Getenv(v)); e != "" {
			return e
		}
	}
	return ""
}

// editorCommand is the command that runs editor, a command line from VISUAL
// or EDITOR, on path (#2892). One that names a program as a whole, a path
// with a space in it among them, is run as that program, as before
// (editorWholeProgram). Any other is run as git runs it (editorArgs), so an
// editor with arguments, such as code --wait or emacsclient -t, runs: it was
// run as one program's name, which failed, exit 1. #2892 review round 9: on
// Unix, as git decides, by git's shell syntax (editorShellForm), so
// ~/bin/vim and $HOME/bin/vim are expanded by the shell.
//
// #2892 review round 1: a name found only through a relative PATH entry, "."
// or an empty one (exec.ErrDot), is refused, as Go's exec and v0.55.0
// refused it: it was taken for a name not found, and the shell ran it from
// the working directory, where anyone who can write there could have put
// one.
//
// #2892 review rounds 4 and 7: it is looked up (editorLookPath) in the PATH
// it runs with, in either form (editorEnv), PATH's absolute entries or
// /usr/bin:/bin; note is a note for stderr on that PATH, or "". A command
// line that names a program, not in the shell form, found nowhere there is
// refused, rather than run through the shell, which would fail to find it
// too, after the example config is created. command makes the command:
// exec.Command (commandFunc).
func editorCommand(editor, path string, command commandFunc) (cmd *exec.Cmd, note string, err error) {
	env, lookup, note := editorEnv()
	if !editorWholeProgram(editor) {
		name, args := editorArgs(editor, path)
		cmd = command(name, args...)
		cmd.Env = env
		return cmd, note, nil
	}
	var name string
	args := []string{path}
	prog, err := editorLookPath(editor, lookup)
	switch {
	case errors.Is(err, exec.ErrDot): // on Windows, which looks in the working directory first
		return nil, "", fmt.Errorf("%w; give the editor's full path in VISUAL or EDITOR, or remove the relative entry from PATH", err)
	case err != nil && !editorShellForm(editor):
		return nil, "", fmt.Errorf("%w (looked up in PATH %s)", err, lookup)
	case err != nil:
		name, args = editorArgs(editor, path)
	default:
		name = prog
	}
	cmd = command(name, args...)
	cmd.Env = env
	return cmd, note, nil
}

// commandFunc makes the command that runs a program, as exec.Command does,
// which config --edit runs the editor with; a test gives one whose lookup of
// the program failed (cmd.Err, #2892 review round 6).
type commandFunc func(name string, arg ...string) *exec.Cmd

// cmdExeMeta are the characters cmd.exe reads as its own in a command line:
// & | < > join or redirect commands, ^ escapes, % and ! expand variables, and
// " ( ) quote and group.
const cmdExeMeta = `&|<>^%!"()`

// refuseBatchFileArg reports why the editor prog, the program its command
// resolves to, isn't run on the config file at path on goos, or nil (#2892
// review round 3). Windows runs a .cmd or .bat file through cmd.exe, which
// reads the command line again, and Go's quoting of path is not cmd.exe's:
// code --wait, which resolves to code.cmd, given C:\Users\R&D\.cargoship.yaml,
// opened C:\Users\R, and cmd.exe tried to run D\.cargoship.yaml. So a path
// holding one of cmdExeMeta is refused for such a program.
func refuseBatchFileArg(goos, prog, path string) error {
	if goos != "windows" {
		return nil
	}
	name := strings.ToLower(strings.TrimRight(prog, ". "))
	if !strings.HasSuffix(name, ".cmd") && !strings.HasSuffix(name, ".bat") {
		return nil
	}
	if i := strings.IndexAny(path, cmdExeMeta); i >= 0 {
		return fmt.Errorf("%s is a batch file, which Windows runs through cmd.exe, and cmd.exe would read the %q in "+
			"the config file's path %s as its own; set VISUAL or EDITOR to the editor's .exe", prog, path[i:i+1], path)
	}
	return nil
}

// fallbackEditors are the editors config --edit tries, in order, when VISUAL
// and EDITOR are unset. Windows has notepad, which it always ships, first
// (#1464): with only the Unix editors, --edit failed on a stock Windows.
func fallbackEditors(goos string) []string {
	unix := []string{"nano", "vim", "vi", "emacs"}
	if goos == "windows" {
		return append([]string{"notepad"}, unix...)
	}
	return unix
}

// prepareEditor is the command that opens the config file at path in the
// editor, the editor's name, and a note for stderr on the PATH it runs with,
// or "", as on goos, or why the editor isn't run (#2892).
//
// #2892: VISUAL, else EDITOR, as git, crontab and sudoedit read them, each a
// command line (editorCommand). EDITOR was read first.
func prepareEditor(goos, path string, command commandFunc) (cmd *exec.Cmd, editor, note string, err error) {
	editor = configEditor()
	if editor != "" {
		if cmd, note, err = editorCommand(editor, path, command); err != nil {
			return nil, "", "", fmt.Errorf("editor not run: %w", err)
		}
	} else {
		// Try common editors, as the editor is looked up (editorCommand).
		env, lookup, envNote := editorEnv()
		var prog string
		for _, e := range fallbackEditors(goos) {
			if p, err := editorLookPath(e, lookup); err == nil {
				editor, prog = e, p
				break
			}
		}
		if editor == "" {
			return nil, "", "", fmt.Errorf("no editor found. Set VISUAL or EDITOR environment variable")
		}
		note = envNote
		cmd = command(prog, path)
		cmd.Env = env
	}
	// #2892 review round 6: exec.Command looks a bare name up itself, and
	// keeps what went wrong in cmd.Err, which only cmd.Run returned, after
	// the example was created: on Windows, the first word of a split command
	// line (code --wait) found only in the working directory (exec.ErrDot),
	// or nowhere.
	if cmd.Err != nil {
		return nil, "", "", fmt.Errorf("editor not run: %w", cmd.Err)
	}
	if err := refuseBatchFileArg(goos, cmd.Path, path); err != nil {
		return nil, "", "", fmt.Errorf("editor not run: %w", err)
	}
	return cmd, editor, note, nil
}

// editConfig opens the config file in use, or --file, in the editor, and
// checks what it saved.
//
// The editor is the user's own VISUAL or EDITOR, or one of fallbackEditors
// found on PATH, given CargoShip's own config path: the "taint" is the
// invoking user's environment, and they could run the editor directly anyway.
func editConfig() error { return editConfigOn(runtime.GOOS, exec.Command) }

// editConfigOn is editConfig, run as on goos, with command making the
// editor's command (commandFunc).
func editConfigOn(goos string, command commandFunc) error {
	// #982: edit the config in use (or --file), not always ~/.cargoship.yaml,
	// which would shadow a ~/.cargoship.yml or ~/.config/cargoship one.
	// #2709 review round 8, 1: in place, as v0.54.0 edited it. A link in the
	// working directory is refused before the editor runs, and said of,
	// loudly, if one is there once it exits (config.ConfigEdit).
	// #2892 review round 5: the editor is found and checked, against the
	// file it is to open, before the example is created there (prepareEditor).
	// Each refusal came after, so it left the unedited example in place, for
	// every later command to read.
	var cmd *exec.Cmd
	var editor, envNote string
	edit, err := config.StartConfigEditWith(configFile, config.GenerateExampleConfig(), func(path string) error {
		var err error
		cmd, editor, envNote, err = prepareEditor(goos, path, command)
		return err
	})
	switch {
	case errors.Is(err, config.ErrUnsupportedConfigFormat):
		return fmt.Errorf("%w: --file: %w", ErrUsage, err)
	case err != nil:
		// A link in the working directory (#2709 review), a directory others
		// can create entries in (#2765), a file it can't create, or an
		// editor not found or refused (prepareEditor).
		return err
	}
	if edit.Created {
		termsafe.Printf("Creating new configuration file at %s\n", edit.Path)
	}

	termsafe.Printf("Opening %s with %s...\n", edit.Path, editor)
	if envNote != "" {
		_, _ = fmt.Fprintf(termsafe.Stderr(), "Note: %s\n", envNote)
	}
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	// #2892 review round 8: an editor that fails, or can't start, once the
	// example was created for it leaves no unedited example for every later
	// command to read (ConfigEdit.RemoveUnedited). One it changed is kept.
	start := time.Now()
	if err := cmd.Run(); err != nil {
		switch removed, rerr := edit.RemoveUnedited(); {
		case rerr != nil:
			_, _ = fmt.Fprintf(termsafe.Stderr(), "Warning: %v\n", rerr)
		case removed:
			_, _ = fmt.Fprintf(termsafe.Stderr(), "Note: removed %s, the example config it created, unchanged, as "+
				"the editor failed\n", edit.Path)
		}
		return fmt.Errorf("editor failed: %w", err)
	}

	// Validate the edited configuration. #2616: as the commands check it
	// (refuseUnreadableConfig), not by LoadConfig's own checks, which passed
	// a magika.timeout of 0s that every command refuses. #1045: a failure
	// used to be printed, exit 0, so a script (or a user who missed the
	// line) carried on with a config that can't load. #2709 review round 5:
	// what the editor saved, not the file as the run read it first
	// (config.PinConfigFile). Round 7, 1: an editor that returned at once
	// with the file unchanged may run on after it returns: the note says so.
	note, err := edit.Finish(time.Since(start))
	if err != nil {
		return err
	}
	if note != "" {
		_, _ = fmt.Fprintf(termsafe.Stderr(), "Warning: %s\n", note)
		return nil
	}

	termsafe.Printf("✅ Configuration saved and validated successfully!\n")
	return nil
}

func init() {
	// This command will be added to root in root.go
}
