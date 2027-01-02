// Package config provides centralized configuration management for CargoShip
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/viper"
	"gopkg.in/yaml.v3"

	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// validShardStrategies is the accepted set for cargohold.shard_strategy.
//
// #316: this mirrors pipeline.ShardStrategies(). It is duplicated rather than
// imported because pkg/pipeline already imports pkg/config, so the dependency
// can only go one way. TestShardStrategiesMatchConfig in pkg/pipeline asserts
// the two stay identical — before #316 this list omitted "round-robin", so a
// config file naming the actual default strategy was rejected.
var validShardStrategies = map[string]bool{
	"round-robin": true,
	"hash":        true,
	"size":        true,
	"type":        true,
	"directory":   true,
}

// ValidShardStrategies returns the accepted cargohold.shard_strategy values in
// a stable order, for error messages and for cross-package parity checks.
func ValidShardStrategies() []string {
	return []string{"round-robin", "hash", "size", "type", "directory"}
}

// Config represents the complete CargoShip configuration
type Config struct {
	AWS       AWSConfig       `yaml:"aws" mapstructure:"aws"`
	Storage   StorageConfig   `yaml:"storage" mapstructure:"storage"`
	Upload    UploadConfig    `yaml:"upload" mapstructure:"upload"`
	Metrics   MetricsConfig   `yaml:"metrics" mapstructure:"metrics"`
	Logging   LoggingConfig   `yaml:"logging" mapstructure:"logging"`
	Security  SecurityConfig  `yaml:"security" mapstructure:"security"`
	CargoHold CargoHoldConfig `yaml:"cargohold" mapstructure:"cargohold"`
	Magika    MagikaConfig    `yaml:"magika" mapstructure:"magika"`
}

// AWSConfig contains AWS-specific configuration
type AWSConfig struct {
	Region          string `yaml:"region" mapstructure:"region"`
	Profile         string `yaml:"profile" mapstructure:"profile"`
	AccessKeyID     string `yaml:"access_key_id,omitempty" mapstructure:"access_key_id"`
	SecretAccessKey string `yaml:"secret_access_key,omitempty" mapstructure:"secret_access_key"`
	SessionToken    string `yaml:"session_token,omitempty" mapstructure:"session_token"`
	S3Endpoint      string `yaml:"s3_endpoint,omitempty" mapstructure:"s3_endpoint"`
	UsePathStyle    bool   `yaml:"use_path_style" mapstructure:"use_path_style"`
	MaxRetries      int    `yaml:"max_retries" mapstructure:"max_retries"`
	RetryMaxDelay   string `yaml:"retry_max_delay" mapstructure:"retry_max_delay"`
	RequestTimeout  string `yaml:"request_timeout" mapstructure:"request_timeout"`
}

// StorageConfig contains S3 storage configuration
type StorageConfig struct {
	DefaultBucket       string            `yaml:"default_bucket" mapstructure:"default_bucket"`
	DefaultStorageClass string            `yaml:"default_storage_class" mapstructure:"default_storage_class"`
	KMSKeyID            string            `yaml:"kms_key_id,omitempty" mapstructure:"kms_key_id"`
	SSEEncryption       bool              `yaml:"sse_encryption" mapstructure:"sse_encryption"`
	ObjectTagging       map[string]string `yaml:"object_tagging,omitempty" mapstructure:"object_tagging"`
	MetadataDirective   string            `yaml:"metadata_directive" mapstructure:"metadata_directive"`
}

// UploadConfig contains upload optimization settings
type UploadConfig struct {
	MaxConcurrency       int    `yaml:"max_concurrency" mapstructure:"max_concurrency"`
	ChunkSize            string `yaml:"chunk_size" mapstructure:"chunk_size"`
	EnableAdaptiveSizing bool   `yaml:"enable_adaptive_sizing" mapstructure:"enable_adaptive_sizing"`
	MaxPrefixes          int    `yaml:"max_prefixes" mapstructure:"max_prefixes"`
	PrefixPattern        string `yaml:"prefix_pattern" mapstructure:"prefix_pattern"`
	CompressionType      string `yaml:"compression_type" mapstructure:"compression_type"`
	CompressionLevel     int    `yaml:"compression_level" mapstructure:"compression_level"`
	ChecksumAlgorithm    string `yaml:"checksum_algorithm" mapstructure:"checksum_algorithm"`
	MemoryLimit          string `yaml:"memory_limit,omitempty" mapstructure:"memory_limit"`
}

// MetricsConfig contains CloudWatch metrics configuration
type MetricsConfig struct {
	Enabled       bool   `yaml:"enabled" mapstructure:"enabled"`
	Namespace     string `yaml:"namespace" mapstructure:"namespace"`
	FlushInterval string `yaml:"flush_interval" mapstructure:"flush_interval"`
	BatchSize     int    `yaml:"batch_size" mapstructure:"batch_size"`
	Region        string `yaml:"region,omitempty" mapstructure:"region"`
	DryRun        bool   `yaml:"dry_run" mapstructure:"dry_run"`
}

// LoggingConfig contains logging configuration
type LoggingConfig struct {
	Level      string `yaml:"level" mapstructure:"level"`
	Structured bool   `yaml:"structured" mapstructure:"structured"`
	Timestamp  bool   `yaml:"timestamp" mapstructure:"timestamp"`
	Caller     bool   `yaml:"caller" mapstructure:"caller"`
	Output     string `yaml:"output,omitempty" mapstructure:"output"`
}

// SecurityConfig contains security-related settings
type SecurityConfig struct {
	RequireEncryption     bool     `yaml:"require_encryption" mapstructure:"require_encryption"`
	AllowedRegions        []string `yaml:"allowed_regions,omitempty" mapstructure:"allowed_regions"`
	AllowedStorageClasses []string `yaml:"allowed_storage_classes,omitempty" mapstructure:"allowed_storage_classes"`
	MaxFileSize           string   `yaml:"max_file_size,omitempty" mapstructure:"max_file_size"`
	BlockedExtensions     []string `yaml:"blocked_extensions,omitempty" mapstructure:"blocked_extensions"`
}

// CargoHoldConfig contains CargoHold-specific settings (Issue #101)
type CargoHoldConfig struct {
	Enable           bool   `yaml:"enable" mapstructure:"enable"`
	ShardCount       int    `yaml:"shard_count" mapstructure:"shard_count"`
	ShardStrategy    string `yaml:"shard_strategy" mapstructure:"shard_strategy"`
	CompressionLevel int    `yaml:"compression_level" mapstructure:"compression_level"`
}

// MagikaConfig contains Magika AI file type detection settings (Issue #30)
type MagikaConfig struct {
	Enabled       bool   `yaml:"enabled" mapstructure:"enabled"`
	BinaryPath    string `yaml:"binary_path,omitempty" mapstructure:"binary_path"`
	BatchSize     int    `yaml:"batch_size" mapstructure:"batch_size"`
	Timeout       string `yaml:"timeout" mapstructure:"timeout"`
	EnableCache   bool   `yaml:"enable_cache" mapstructure:"enable_cache"`
	UseMimeType   bool   `yaml:"use_mime_type" mapstructure:"use_mime_type"`
	IncludeScores bool   `yaml:"include_scores" mapstructure:"include_scores"`
}

// DefaultConfig returns a configuration with sensible defaults
func DefaultConfig() *Config {
	return &Config{
		// #989: no region and no storage class by default. Both are read, so
		// a baked-in value would override AWS_REGION / the profile and the
		// commands' own STANDARD default without the user ever choosing it.
		AWS: AWSConfig{
			MaxRetries:     3,
			RetryMaxDelay:  "30s",
			RequestTimeout: "5m",
		},
		Storage: StorageConfig{
			SSEEncryption:     true,
			MetadataDirective: "REPLACE",
		},
		Upload: UploadConfig{
			MaxConcurrency:       8,
			ChunkSize:            "16MB",
			EnableAdaptiveSizing: true,
			MaxPrefixes:          8,
			PrefixPattern:        "hash",
			CompressionType:      "zstd",
			CompressionLevel:     3,
			ChecksumAlgorithm:    "SHA256",
		},
		Metrics: MetricsConfig{
			Enabled:       true,
			Namespace:     "CargoShip/Production",
			FlushInterval: "30s",
			BatchSize:     20,
			DryRun:        false,
		},
		Logging: LoggingConfig{
			Level:      "info",
			Structured: false,
			Timestamp:  true,
			Caller:     false,
		},
		Security: SecurityConfig{
			RequireEncryption: false,
			AllowedStorageClasses: []string{
				"STANDARD",
				"STANDARD_IA",
				"ONEZONE_IA",
				"INTELLIGENT_TIERING",
				"GLACIER",
				"DEEP_ARCHIVE",
			},
		},
		CargoHold: CargoHoldConfig{
			Enable:           true,
			ShardCount:       10,
			ShardStrategy:    "hash",
			CompressionLevel: 3,
		},
		Magika: MagikaConfig{
			Enabled:       false, // Opt-in for backward compatibility
			BinaryPath:    "",    // Auto-discover via PATH
			BatchSize:     100,
			Timeout:       "30s",
			EnableCache:   true,
			UseMimeType:   false, // Use content type label
			IncludeScores: false,
		},
	}
}

// Manager handles configuration loading, validation, and management
type Manager struct {
	config     *Config
	configPath string
	viper      *viper.Viper
}

// NewManager creates a new configuration manager
func NewManager() *Manager {
	return &Manager{
		config: DefaultConfig(),
		viper:  viper.New(),
	}
}

// LoadConfig loads the configuration from the config file over the defaults.
//
// #1256: no key is read from the environment. SetEnvPrefix("CARGOSHIP") with
// AutomaticEnv() used to let a variable such as "CARGOSHIP_AWS.REGION" beat the
// file, which the docs say nothing can.
func (m *Manager) LoadConfig(configPath string) error {
	if err := m.ReadConfig(configPath); err != nil {
		return err
	}

	// Validate configuration
	if err := m.validateConfig(); err != nil {
		return fmt.Errorf("config validation failed: %w", err)
	}

	return nil
}

// ReadConfig reads the configuration from the config file over the defaults,
// as LoadConfig does, but doesn't validate it (#2616): config --validate
// checks the file as the commands check it, key by key, and reports each
// value they don't read rather than stop at the first. A key whose value
// can't be decoded into Config is named in the error and keeps its default;
// the others are still read.
func (m *Manager) ReadConfig(configPath string) error {
	m.configPath = configPath

	// Set up viper
	m.viper.SetConfigType("yaml")

	// Set defaults
	m.setDefaults()

	// #890: resolve the file ourselves, YAML only. Letting viper search by
	// name found .cargoship.toml (or .json, ...) and then decoded it as YAML.
	// #2709: viper reads the bytes read from the handle the search checked.
	cf, _, err := LoadConfigFile(configPath)
	if err != nil {
		return err
	}
	if cf != nil {
		if err := cf.ReadInto(m.viper); err != nil {
			return fmt.Errorf("failed to read config file %s: %w", cf.Path, err) // #1349: name it
		}
	}
	m.readBoolsAsTheCommands()

	// Unmarshal into struct. #2958: cargohold.shard_strategy in any case, as
	// --shard-strategy, whatever else fails to decode.
	err = m.viper.Unmarshal(m.config)
	m.config.CargoHold.ShardStrategy = strings.ToLower(m.config.CargoHold.ShardStrategy)
	if err != nil {
		return fmt.Errorf("failed to unmarshal config: %w", err)
	}
	return nil
}

// readBoolsAsTheCommands sets each boolean key the commands read
// (ReadFileSettings) that the file gives as a string, a YAML 1.1 boolean such
// as yes or off, to the boolean decodeBool reads it as (#2616). The commands
// read and enforce security.require_encryption: yes, and the struct decode
// refused it, so config --validate, --show and --edit failed on a file every
// other command took. #2889: and the magika booleans, which the upload
// commands read so too (ReadMagika).
func (m *Manager) readBoolsAsTheCommands() {
	for _, key := range append([]string{requireEncryptionKey, sseEncryptionKey}, magikaBoolKeys...) {
		s, ok := m.viper.Get(key).(string)
		if !ok {
			continue
		}
		if b, err := decodeBool(&yaml.Node{Kind: yaml.ScalarNode, Value: s}); err == nil {
			m.viper.Set(key, b)
		}
	}
}

// setDefaults sets default values in viper
func (m *Manager) setDefaults() {
	defaults := DefaultConfig()

	// AWS defaults
	m.viper.SetDefault("aws.region", defaults.AWS.Region)
	m.viper.SetDefault("aws.max_retries", defaults.AWS.MaxRetries)
	m.viper.SetDefault("aws.retry_max_delay", defaults.AWS.RetryMaxDelay)
	m.viper.SetDefault("aws.request_timeout", defaults.AWS.RequestTimeout)

	// Storage defaults
	m.viper.SetDefault("storage.default_storage_class", defaults.Storage.DefaultStorageClass)
	m.viper.SetDefault("storage.sse_encryption", defaults.Storage.SSEEncryption)
	m.viper.SetDefault("storage.metadata_directive", defaults.Storage.MetadataDirective)

	// Upload defaults
	m.viper.SetDefault("upload.max_concurrency", defaults.Upload.MaxConcurrency)
	m.viper.SetDefault("upload.chunk_size", defaults.Upload.ChunkSize)
	m.viper.SetDefault("upload.enable_adaptive_sizing", defaults.Upload.EnableAdaptiveSizing)
	m.viper.SetDefault("upload.max_prefixes", defaults.Upload.MaxPrefixes)
	m.viper.SetDefault("upload.prefix_pattern", defaults.Upload.PrefixPattern)
	m.viper.SetDefault("upload.compression_type", defaults.Upload.CompressionType)
	m.viper.SetDefault("upload.compression_level", defaults.Upload.CompressionLevel)
	m.viper.SetDefault("upload.checksum_algorithm", defaults.Upload.ChecksumAlgorithm)

	// Metrics defaults
	m.viper.SetDefault("metrics.enabled", defaults.Metrics.Enabled)
	m.viper.SetDefault("metrics.namespace", defaults.Metrics.Namespace)
	m.viper.SetDefault("metrics.flush_interval", defaults.Metrics.FlushInterval)
	m.viper.SetDefault("metrics.batch_size", defaults.Metrics.BatchSize)
	m.viper.SetDefault("metrics.dry_run", defaults.Metrics.DryRun)

	// Logging defaults
	m.viper.SetDefault("logging.level", defaults.Logging.Level)
	m.viper.SetDefault("logging.structured", defaults.Logging.Structured)
	m.viper.SetDefault("logging.timestamp", defaults.Logging.Timestamp)
	m.viper.SetDefault("logging.caller", defaults.Logging.Caller)

	// Security defaults
	m.viper.SetDefault("security.require_encryption", defaults.Security.RequireEncryption)
	m.viper.SetDefault("security.allowed_storage_classes", defaults.Security.AllowedStorageClasses)

	// CargoHold defaults (Issue #101)
	m.viper.SetDefault("cargohold.enable", defaults.CargoHold.Enable)
	m.viper.SetDefault("cargohold.shard_count", defaults.CargoHold.ShardCount)
	m.viper.SetDefault("cargohold.shard_strategy", defaults.CargoHold.ShardStrategy)
	m.viper.SetDefault("cargohold.compression_level", defaults.CargoHold.CompressionLevel)

	// Magika defaults (Issue #30)
	m.viper.SetDefault("magika.enabled", defaults.Magika.Enabled)
	m.viper.SetDefault("magika.binary_path", defaults.Magika.BinaryPath)
	m.viper.SetDefault("magika.batch_size", defaults.Magika.BatchSize)
	m.viper.SetDefault("magika.timeout", defaults.Magika.Timeout)
	m.viper.SetDefault("magika.enable_cache", defaults.Magika.EnableCache)
	m.viper.SetDefault("magika.use_mime_type", defaults.Magika.UseMimeType)
	m.viper.SetDefault("magika.include_scores", defaults.Magika.IncludeScores)
}

// validateConfig validates the loaded configuration
func (m *Manager) validateConfig() error {
	// aws.region is optional (#989): without it the region comes from
	// AWS_REGION / the profile, else the bucket's own.

	// Validate storage class; unset means the commands' default (STANDARD).
	// #1651: as the writers read it, so "standard", which every writer takes,
	// isn't refused here.
	if sc := m.config.Storage.DefaultStorageClass; sc != "" && !awsconfig.IsValidStorageClass(awsconfig.NormalizeStorageClass(sc)) {
		return fmt.Errorf("invalid storage class: %s", sc)
	}

	// Validate upload settings
	if m.config.Upload.MaxConcurrency < 1 || m.config.Upload.MaxConcurrency > 100 {
		return fmt.Errorf("max_concurrency must be between 1 and 100")
	}

	// Validate metrics settings
	if m.config.Metrics.Enabled && m.config.Metrics.Namespace == "" {
		return fmt.Errorf("metrics.namespace is required when metrics are enabled")
	}

	// Validate logging level
	validLogLevels := map[string]bool{
		"debug": true,
		"info":  true,
		"warn":  true,
		"error": true,
	}

	if !validLogLevels[m.config.Logging.Level] {
		return fmt.Errorf("invalid log level: %s", m.config.Logging.Level)
	}

	// Validate CargoHold settings (Issue #101)
	if m.config.CargoHold.ShardCount < 1 || m.config.CargoHold.ShardCount > 100 {
		return fmt.Errorf("cargohold.shard_count must be between 1 and 100")
	}

	if !validShardStrategies[m.config.CargoHold.ShardStrategy] {
		return fmt.Errorf("invalid cargohold.shard_strategy: %s (valid: %s)",
			m.config.CargoHold.ShardStrategy, strings.Join(ValidShardStrategies(), ", "))
	}

	if m.config.CargoHold.CompressionLevel < 1 || m.config.CargoHold.CompressionLevel > 22 {
		return fmt.Errorf("cargohold.compression_level must be between 1 and 22 (zstd range)")
	}

	// Validate Magika settings (Issue #30) as the commands do (#2616): a
	// timeout that isn't above zero, enabled or not, and a negative
	// batch_size (#3027). 0 is the detector's default. This refused a
	// batch_size of 0 and passed a timeout of 0s, which every command
	// refuses.
	return m.config.Magika.check()
}

// GetConfig returns the current configuration
func (m *Manager) GetConfig() *Config {
	return m.config
}

// SaveConfig saves the current configuration to file
func (m *Manager) SaveConfig(path string) error {
	if path == "" {
		if m.configPath != "" {
			path = m.configPath
		} else {
			home, err := os.UserHomeDir()
			if err != nil {
				return fmt.Errorf("failed to get home directory: %w", err)
			}
			path = filepath.Join(home, ".cargoship.yaml")
		}
	}

	// Create directory if it doesn't exist
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("failed to create config directory: %w", err)
	}

	// Marshal to YAML
	data, err := yaml.Marshal(m.config)
	if err != nil {
		return fmt.Errorf("failed to marshal config: %w", err)
	}
	// The format floor first, as every writer of a config file writes it
	// (#3166): Config has no field of its own for it.
	data = append([]byte(FloorLine+"\n"), data...)

	// Write to file
	if err := os.WriteFile(path, data, 0644); err != nil {
		return fmt.Errorf("failed to write config file: %w", err)
	}
	UnpinConfigFile() // a reader after this reads what was written (#2709 review round 4)

	m.configPath = path
	return nil
}

// UpdateConfig updates specific configuration values
func (m *Manager) UpdateConfig(updates map[string]interface{}) error {
	for key, value := range updates {
		m.viper.Set(key, value)
	}

	// Re-unmarshal the configuration
	if err := m.viper.Unmarshal(m.config); err != nil {
		return fmt.Errorf("failed to update config: %w", err)
	}

	// Validate updated configuration
	if err := m.validateConfig(); err != nil {
		return fmt.Errorf("updated config validation failed: %w", err)
	}

	return nil
}

// GetDuration parses a duration string from config
func (m *Manager) GetDuration(key string) (time.Duration, error) {
	value := m.viper.GetString(key)
	if value == "" {
		return 0, fmt.Errorf("duration not found: %s", key)
	}

	return time.ParseDuration(value)
}

// GetBytes parses a byte size string from config (e.g., "16MB", "1GB")
func (m *Manager) GetBytes(key string) (int64, error) {
	value := m.viper.GetString(key)
	if value == "" {
		return 0, fmt.Errorf("byte size not found: %s", key)
	}

	return parseBytes(value)
}

// parseBytes parses byte size strings like "16MB", "1GB", etc.
func parseBytes(s string) (int64, error) {
	multipliers := map[string]int64{
		"B":  1,
		"KB": 1024,
		"MB": 1024 * 1024,
		"GB": 1024 * 1024 * 1024,
		"TB": 1024 * 1024 * 1024 * 1024,
	}

	// Simple parsing - in production, use a more robust parser
	var value float64
	var unit string

	n, err := fmt.Sscanf(s, "%f%s", &value, &unit)
	if err != nil || n != 2 {
		return 0, fmt.Errorf("invalid byte size format: %s", s)
	}

	multiplier, ok := multipliers[unit]
	if !ok {
		return 0, fmt.Errorf("unknown unit: %s", unit)
	}

	return int64(value * float64(multiplier)), nil
}

// exampleConfig is the config `config --generate` prints and `config --edit`
// starts a missing file from (#989). It names only the keys CargoShip reads
// (readKeys), each commented out but the format floor (FloorLine, #3166),
// which sets nothing, so saving it as-is changes nothing: a region,
// profile, storage class or key the user never chose can't take effect, and
// no run warns about keys that have no effect.
const exampleConfig = `# CargoShip configuration. CargoShip reads only the keys below; a flag on the
# command line beats each one. Uncomment and set the ones you want.
#
# Every config file for v0.58.0 and later carries this line; one without it
# is refused, as a file a release before v0.58.0 read.
` + FloorLine + `
#
# aws:
#   # Used when --region, AWS_REGION, AWS_DEFAULT_REGION and the AWS profile
#   # give no region (before the bucket's own region).
#   region: eu-west-1
#   # Used when --profile, AWS_PROFILE and AWS_DEFAULT_PROFILE are unset.
#   profile: my-profile
#
# storage:
#   # The default --storage-class of upload, sync, create upload, migrate and
#   # ghostship run (otherwise STANDARD).
#   default_storage_class: INTELLIGENT_TIERING
#   # The default --kms-key-id of upload, sync, create upload, migrate and
#   # ghostship run.
#   kms_key_id: alias/my-archive-key
#
# security:
#   # true: upload, sync, create upload, migrate and ghostship run refuse to
#   # run without a KMS key, and resume refuses an upload started without one.
#   require_encryption: true
#
# magika:
#   # AI file-type detection (pip install magika).
#   enabled: true
#   batch_size: 100
#   timeout: 30s
#   enable_cache: true
#
# cost_control:
#   # The budget store upload, sync and the other budget-checked commands
#   # enforce from, when CARGOSHIP_BUDGET_STORE is unset: an absolute path,
#   # ~/path, or s3://bucket/prefix to share budgets across machines.
#   budget_store_location: s3://my-bucket/budgets
#   # true: the budget gate refuses an upload whose cost it would have to price
#   # from CargoShip's built-in table, rather than enforce a budget on it.
#   require_live_pricing: true
#   # Your contract pricing, applied on top of AWS's list prices. Estimates and
#   # cost records show list, net and savings; budgets are enforced on net.
#   pricing:
#     # Percent off list, one after another in this order. storage_classes and
#     # components (storage, requests, retrieval, egress, monitoring) limit one.
#     discounts:
#       - name: EDP
#         percent: 8
#       - name: PPA archive
#         percent: 15
#         storage_classes: [GLACIER, DEEP_ARCHIVE]
#         components: [storage]
#     # Fixed negotiated rates that replace a class's list price. They are taken
#     # as net already: no discount applies on top of one.
#     price_overrides:
#       DEEP_ARCHIVE:
#         storage_per_gb_month: 0.0008
#     # AWS's Global Data Egress Waiver, if your payer account is covered: the
#     # restore estimate of data transfer out is then net of it.
#     egress_waiver:
#       program: gdew
#       percent: 100
`

// GenerateExampleConfig returns the example configuration: every key
// CargoShip reads, commented out.
func GenerateExampleConfig() string {
	return exampleConfig
}
