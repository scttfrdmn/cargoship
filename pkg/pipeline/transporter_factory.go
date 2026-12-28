package pipeline

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	s3transport "github.com/scttfrdmn/cargoship/pkg/aws/s3"
	"github.com/scttfrdmn/cargoship/pkg/s3optimization"
)

// transporterAdapter adapts transporters to the BasicTransporter interface
// Handles both value and pointer Archive types
type transporterAdapter struct {
	uploadFunc func(ctx context.Context, archive s3transport.Archive) (*s3transport.UploadResult, error)
	config     awsconfig.S3Config

	// stop ends the transporter's background goroutines, or is nil for one
	// that starts none (#1991).
	stop     func() error
	stopOnce sync.Once
	stopErr  error
}

// Close ends the transporter's background goroutines. The staging and
// adaptive transporters start them as they are built, and the adapter hid
// the Stop that ends them, so they ran until the process exited (#1991). A
// Pipeline closes its transporter as each Run returns. Upload still works
// after Close, since those goroutines never took part in an upload: these
// types upload through the embedded basic transporter (#1044). Close can be
// called more than once.
func (a *transporterAdapter) Close() error {
	a.stopOnce.Do(func() {
		if a.stop != nil {
			a.stopErr = a.stop()
		}
	})
	return a.stopErr
}

func (a *transporterAdapter) Upload(ctx context.Context, archive s3transport.Archive) (*s3transport.UploadResult, error) {
	return a.uploadFunc(ctx, archive)
}

func (a *transporterAdapter) GetConfig() awsconfig.S3Config {
	return a.config
}

// wrapTransporter creates an adapter for transporters that take *Archive (pointer)
func wrapPointerTransporter(t interface {
	Upload(ctx context.Context, archive *s3transport.Archive) (*s3transport.UploadResult, error)
}, config awsconfig.S3Config) *transporterAdapter {
	return &transporterAdapter{
		uploadFunc: func(ctx context.Context, archive s3transport.Archive) (*s3transport.UploadResult, error) {
			return t.Upload(ctx, &archive)
		},
		config: config,
	}
}

// wrapTransporter creates an adapter for transporters that take Archive (value)
func wrapValueTransporter(t interface {
	Upload(ctx context.Context, archive s3transport.Archive) (*s3transport.UploadResult, error)
}, config awsconfig.S3Config) *transporterAdapter {
	return &transporterAdapter{
		uploadFunc: t.Upload,
		config:     config,
	}
}

// TransporterType defines the type of S3 transporter to use
type TransporterType string

const (
	// TransporterBasic uses simple AWS SDK multipart upload
	TransporterBasic TransporterType = "basic"

	// TransporterStaging uses staging transporter with predictive staging
	// and content-aware chunking (DEFAULT, recommended for most use cases)
	TransporterStaging TransporterType = "staging"

	// TransporterAdaptive uses adaptive transporter with real-time
	// network adaptation and parameter tuning
	TransporterAdaptive TransporterType = "adaptive"

	// TransporterOptimized uses optimized transporter with BBR/CUBIC
	// congestion control and S3-specific optimizations
	TransporterOptimized TransporterType = "optimized"
)

// TransporterConfig configures the creation of a pipeline transporter
type TransporterConfig struct {
	// Type specifies which transporter implementation to use
	Type TransporterType

	// S3Client is the AWS S3 client
	S3Client *s3.Client

	// S3Config contains S3-specific configuration
	S3Config awsconfig.S3Config

	// EnableOptimization enables BBR/CUBIC congestion control,
	// adaptive staging, BDP optimization, and other advanced features
	EnableOptimization bool

	// CongestionControl specifies the congestion control algorithm
	// Valid values: "bbr", "cubic", "auto" (auto selects BBR with CUBIC fallback)
	CongestionControl string

	// DisableStaging disables adaptive staging (reduces memory usage)
	// Only applies to staging and adaptive transporters
	DisableStaging bool

	// Logger for transporter operations (optional, uses default if nil)
	Logger *slog.Logger
}

// NewPipelineTransporter creates a new S3 transporter based on the provided configuration
//
// The factory handles:
// - Creating the appropriate transporter type (basic, staging, adaptive, optimized)
// - Configuring optimization features (BBR/CUBIC, staging, BDP)
// - Graceful degradation if optional components are unavailable
// - Returning a BasicTransporter interface that works with all implementations
//
// The staging, adaptive and optimized transporters it returns are also an
// io.Closer. The staging and adaptive ones start background goroutines as
// they are built, and Close ends them (#1991). A Pipeline's Run closes a
// transporter this function made, in PipelineConfig.Transporter, as it
// returns. The transporter still uploads after that, so another run can use
// it. A caller that never runs a pipeline with it, including one whose
// NewPipeline fails, must close it itself (#1742):
//
//	if c, ok := transporter.(io.Closer); ok {
//	    _ = c.Close()
//	}
//
// Close can be called more than once.
//
// Example usage:
//
//	config := TransporterConfig{
//	    Type:               TransporterStaging,
//	    S3Client:           s3Client,
//	    S3Config:           s3cfg,
//	    EnableOptimization: true,
//	    CongestionControl:  "auto",
//	}
//	transporter, err := NewPipelineTransporter(config)
func NewPipelineTransporter(config TransporterConfig) (s3transport.BasicTransporter, error) {
	// Validate configuration
	if config.S3Client == nil {
		return nil, fmt.Errorf("S3Client is required")
	}
	// #2880 review, round 7: the transporter's writes report how S3
	// answered each attempt, to the uploader's writeAnswers on their
	// context (withWriteAnswers).
	config.S3Client = answeringClient(config.S3Client)

	// Set default logger if not provided
	logger := config.Logger
	if logger == nil {
		logger = slog.Default()
	}

	// Create base S3 config with pipeline-appropriate defaults
	s3Config := config.S3Config
	if s3Config.Bucket == "" {
		return nil, fmt.Errorf("S3Config.Bucket is required")
	}

	// Set sensible defaults for multipart upload if not configured
	if s3Config.MultipartChunkSize == 0 {
		s3Config.MultipartChunkSize = 64 * 1024 * 1024 // 64MB (matches pipeline default)
	}
	if s3Config.Concurrency == 0 {
		s3Config.Concurrency = 4 // Conservative default
	}

	// Create transporter based on type
	switch config.Type {
	case TransporterBasic:
		return createBasicTransporter(config.S3Client, s3Config, logger)

	case TransporterStaging:
		return createStagingTransporter(config, s3Config, logger)

	case TransporterAdaptive:
		return createAdaptiveTransporter(config, s3Config, logger)

	case TransporterOptimized:
		return createOptimizedTransporter(config, s3Config, logger)

	default:
		return nil, fmt.Errorf("unknown transporter type: %s (valid: basic, staging, adaptive, optimized)", config.Type)
	}
}

// createBasicTransporter creates a basic S3 transporter using AWS SDK uploader.
//
// The "created … transporter" lines here and below log at debug level (#1382):
// they're construction details, the command already prints the transporter it
// chose, and at INFO they were the one log line `upload --quiet` still wrote.
// --verbose shows them.
func createBasicTransporter(s3Client *s3.Client, s3Config awsconfig.S3Config, logger *slog.Logger) (s3transport.BasicTransporter, error) {
	transporter := s3transport.NewTransporter(s3Client, s3Config)
	logger.Debug("created basic S3 transporter",
		"bucket", s3Config.Bucket,
		"chunk_size", s3Config.MultipartChunkSize,
		"concurrency", s3Config.Concurrency)
	return transporter, nil
}

// createStagingTransporter creates a staging transporter with predictive staging
func createStagingTransporter(config TransporterConfig, s3Config awsconfig.S3Config, logger *slog.Logger) (s3transport.BasicTransporter, error) {
	// Create staging configuration
	stagingConfig := &s3transport.StagingConfig{
		EnableStaging:       !config.DisableStaging,
		EnableNetworkAdapt:  config.EnableOptimization,
		EnableOptimization:  config.EnableOptimization,
		StageAheadChunks:    3, // Default: stage 3 chunks ahead
		MaxStagingMemoryMB:  factoryStagingCapMB(s3Config.MultipartChunkSize),
		NetworkMonitoringHz: 1.0, // Monitor network once per second
		OptimizationConfig:  nil, // Will be set if optimization enabled
	}

	// Configure S3 optimization if enabled
	if config.EnableOptimization {
		stagingConfig.OptimizationConfig = createOptimizationConfig(config.CongestionControl)
	}

	// #1991: its background goroutines run on ctx, which Close cancels.
	ctx, cancel := context.WithCancel(context.Background())
	transporter, err := s3transport.NewStagingTransporter(
		ctx,
		config.S3Client,
		s3Config,
		stagingConfig,
		logger,
	)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to create staging transporter: %w", err)
	}

	logger.Debug("created staging S3 transporter",
		"bucket", s3Config.Bucket,
		"staging_enabled", stagingConfig.EnableStaging,
		"optimization_enabled", config.EnableOptimization,
		"stage_ahead_chunks", stagingConfig.StageAheadChunks)

	// Wrap in interface adapter since StagingTransporter doesn't implement GetConfig yet
	adapter := wrapValueTransporter(transporter, s3Config)
	adapter.stop = stopThenCancel(transporter.Stop, cancel)
	return adapter, nil
}

// factoryStagingCapMB is the staging cap, in MiB, of the staging and
// adaptive transporters the factory makes with parts of partSize bytes:
// 256 MiB, or one part, rounded up to a MiB, when a part is larger.
// TransporterConfig has no field for the cap, and NewStagingTransporter
// refuses a cap under one part (#2481), so parts over 256 MiB failed, with
// an error that said to raise MaxStagingMemoryMB, which a caller of the
// factory can't (#2510's review). One part is the least that stages; a cap
// of several would hold several parts that size in memory.
func factoryStagingCapMB(partSize int64) int {
	const defaultMB = 256
	if mb := (partSize + 1<<20 - 1) >> 20; mb > defaultMB {
		return int(mb)
	}
	return defaultMB
}

// stopThenCancel is a transporter's stop: its Stop, then the cancel of the
// context it was built on, which ends any goroutine Stop leaves (#1991).
func stopThenCancel(stop func() error, cancel context.CancelFunc) func() error {
	return func() error {
		defer cancel()
		return stop()
	}
}

// createAdaptiveTransporter creates an adaptive transporter with real-time network adaptation
func createAdaptiveTransporter(config TransporterConfig, s3Config awsconfig.S3Config, logger *slog.Logger) (s3transport.BasicTransporter, error) {
	// Create base staging configuration
	stagingConfig := &s3transport.StagingConfig{
		EnableStaging:       !config.DisableStaging,
		EnableNetworkAdapt:  true, // Always enable for adaptive
		EnableOptimization:  config.EnableOptimization,
		StageAheadChunks:    3,
		MaxStagingMemoryMB:  factoryStagingCapMB(s3Config.MultipartChunkSize),
		NetworkMonitoringHz: 2.0, // Higher frequency for adaptive
		OptimizationConfig:  nil,
	}

	if config.EnableOptimization {
		stagingConfig.OptimizationConfig = createOptimizationConfig(config.CongestionControl)
	}

	// Create adaptive configuration with real-time adaptation
	adaptiveConfig := &s3transport.AdaptiveTransporterConfig{
		StagingConfig:            stagingConfig,
		EnableRealTimeAdaptation: true,
		AdaptationSensitivity:    0.8, // High sensitivity to network changes
		MinAdaptationInterval:    10,  // 10 seconds minimum between adaptations
		MaxAdaptationsPerSession: 10,  // Max 10 adaptations per upload session
	}

	// #1991: its background goroutines run on ctx, which Close cancels.
	ctx, cancel := context.WithCancel(context.Background())
	transporter, err := s3transport.NewAdaptiveTransporter(
		ctx,
		config.S3Client,
		s3Config,
		adaptiveConfig,
		logger,
	)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to create adaptive transporter: %w", err)
	}

	logger.Debug("created adaptive S3 transporter",
		"bucket", s3Config.Bucket,
		"staging_enabled", stagingConfig.EnableStaging,
		"optimization_enabled", config.EnableOptimization,
		"real_time_adaptation", adaptiveConfig.EnableRealTimeAdaptation)

	// Wrap in interface adapter since AdaptiveTransporter doesn't implement GetConfig yet
	adapter := wrapValueTransporter(transporter, s3Config)
	adapter.stop = stopThenCancel(transporter.Stop, cancel)
	return adapter, nil
}

// createOptimizedTransporter creates an optimized transporter with BBR/CUBIC congestion control
func createOptimizedTransporter(config TransporterConfig, s3Config awsconfig.S3Config, logger *slog.Logger) (s3transport.BasicTransporter, error) {
	// Create optimized transporter with context (it creates the optimizer internally)
	ctx := context.Background()
	transporter, err := s3transport.NewOptimizedTransporter(
		ctx,
		config.S3Client,
		s3Config,
		logger,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create optimized transporter: %w", err)
	}

	logger.Debug("created optimized S3 transporter",
		"bucket", s3Config.Bucket,
		"congestion_control", config.CongestionControl,
		"bbr_enabled", true,
		"cubic_enabled", true)

	// Wrap in interface adapter since OptimizedTransporter takes *Archive (pointer)
	return wrapPointerTransporter(transporter, s3Config), nil
}

// createOptimizationConfig creates an S3 optimization configuration
func createOptimizationConfig(congestionControl string) *s3optimization.Config {
	config := &s3optimization.Config{
		EnableBBR:          false,
		EnableCUBIC:        false,
		PredictiveMode:     true,             // Always enable predictive mode
		AdaptationInterval: 5 * time.Second,  // 5 seconds
		NetworkAdaptation:  true,             // Enable network adaptation
		BufferSize:         64 * 1024 * 1024, // 64MB
		MetricsEnabled:     true,
		LearningRate:       0.1,
	}

	// Configure congestion control based on selection
	switch congestionControl {
	case "bbr":
		config.EnableBBR = true
	case "cubic":
		config.EnableCUBIC = true
	case "auto", "":
		// Auto: prefer BBR, fallback to CUBIC
		config.EnableBBR = true
		config.EnableCUBIC = true // Both enabled = BBR preferred with CUBIC fallback
	}

	return config
}
