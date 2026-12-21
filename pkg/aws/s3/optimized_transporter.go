// Package s3 provides CargoShip integration with the new S3 optimization modules
package s3

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	tmtypes "github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/s3optimization"
)

// OptimizedTransporter provides backward-compatible CargoShip transport using new optimization modules
type OptimizedTransporter struct {
	optimizer *s3optimization.S3Optimizer
	uploader  *transfermanager.Client
	config    awsconfig.S3Config
	logger    *slog.Logger
}

// NewOptimizedTransporter creates a new optimized transporter for CargoShip
func NewOptimizedTransporter(ctx context.Context, s3Client *s3.Client, config awsconfig.S3Config, logger *slog.Logger) (*OptimizedTransporter, error) {
	if s3Client == nil {
		return nil, fmt.Errorf("S3 client cannot be nil")
	}

	if logger == nil {
		logger = slog.Default()
	}

	// Convert CargoShip config to optimization config
	optimizerConfig := &s3optimization.Config{
		EnableBBR:           true,  // Always enable BBR for performance
		EnableCUBIC:         true,  // Always enable CUBIC for performance
		NetworkAdaptation:   true,  // Enable adaptive optimization
		RTTSmoothingFactor:  0.125, // Standard TCP smoothing factor
		MaxConnections:      int(config.Concurrency),
		ConnectionPoolSize:  int(config.Concurrency),
		LoadBalancingMode:   "round_robin",
		HealthCheckInterval: 30 * time.Second,
		BufferSize:          config.MultipartChunkSize,
		CompressionLevel:    6, // Balanced compression
		PipelineDepth:       4,
		MetricsEnabled:      true,
		PredictiveMode:      true,
		AdaptationInterval:  5 * time.Second,
		LearningRate:        0.1,
	}

	// Create the S3 optimizer
	optimizer, err := s3optimization.NewS3Optimizer(ctx, s3Client, optimizerConfig, logger)
	if err != nil {
		return nil, fmt.Errorf("failed to create S3 optimizer: %w", err)
	}

	// #384: transfermanager replaces the deprecated manager.Uploader. It aborts a
	// failed multipart upload by default (no LeavePartsOnError) and manages its own
	// buffers; part size, concurrency, and max-parts map directly.
	// #1493: Transporter's options, MultipartThreshold included.
	uploader := NewTransferClient(s3Client, transferOptions(config), func(o *transfermanager.Options) {
		o.MaxUploadParts = 10000
	})

	transporter := &OptimizedTransporter{
		optimizer: optimizer,
		uploader:  uploader,
		config:    config,
		logger:    logger,
	}

	logger.Info("optimized transporter initialized",
		"bbr_enabled", optimizerConfig.EnableBBR,
		"cubic_enabled", optimizerConfig.EnableCUBIC,
		"adaptive_enabled", optimizerConfig.NetworkAdaptation,
		"predictive_mode", optimizerConfig.PredictiveMode,
		"concurrency", config.Concurrency)

	return transporter, nil
}

// putObjectInput builds the S3 PutObjectInput for an archive. Extracted from
// Upload so the header mapping — notably the #353 Content-Encoding rule — is
// unit-testable without a live S3 client.
func (t *OptimizedTransporter) putObjectInput(archive *Archive) *transfermanager.UploadObjectInput {
	input := &transfermanager.UploadObjectInput{
		Bucket:       aws.String(t.config.Bucket),
		Key:          aws.String(archive.Key),
		Body:         archive.Reader,
		StorageClass: tmtypes.StorageClass(string(archive.StorageClass)),
		Metadata:     archive.Metadata,
	}

	// #353: honor an explicit, caller-set Content-Encoding (empty for CargoShip's
	// own chunks; see Archive.ContentEncoding) — CompressionType is NOT used here.
	if archive.ContentEncoding != "" {
		input.ContentEncoding = aws.String(archive.ContentEncoding)
	}
	// #1077: the caller's tag set (the chunk tag for pipeline chunks).
	if archive.Tagging != "" {
		input.Tagging = aws.String(archive.Tagging)
	}

	// Add KMS encryption if configured
	if t.config.KMSKeyID != "" {
		input.ServerSideEncryption = tmtypes.ServerSideEncryptionAwsKms
		input.SSEKMSKeyID = aws.String(t.config.KMSKeyID)
	}

	return input
}

// Upload performs an optimized CargoShip archive upload using the SDK transfer manager
func (t *OptimizedTransporter) Upload(ctx context.Context, archive *Archive) (*UploadResult, error) {
	if archive == nil {
		return nil, fmt.Errorf("archive cannot be nil")
	}

	startTime := time.Now()

	// Apply network optimizations before upload (best-effort, ignore errors)
	_ = t.optimizer.UpdateNetworkConditions(&s3optimization.NetworkConditions{
		Bandwidth:   100.0, // Mbps - will be auto-detected by BBR/CUBIC
		RTT:         time.Millisecond * 50,
		LastUpdated: time.Now(),
	})

	// #2611: the figures below are of the bytes the body sent, not of
	// archive.Size, which a streamed body, such as a pipeline chunk's,
	// doesn't have. archive is the caller's, so it is copied.
	sending := *archive
	var sent *sentCounter
	sending.Reader, sent = countSent(archive.Reader)

	// Convert CargoShip archive to S3 input (extracted for unit testing).
	input := t.putObjectInput(&sending)

	// transfermanager handles Content-Length and multipart automatically.
	result, err := t.uploader.UploadObject(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("optimized upload failed: %w", err)
	}

	duration := time.Since(startTime)
	size := storedSize(result, sent)

	// Calculate throughput
	var throughput float64
	if size > 0 && duration.Seconds() > 0 {
		bytesPerSecond := float64(size) / duration.Seconds()
		throughput = bytesPerSecond / (1024 * 1024) // Convert to MB/s
	}

	// Convert result back to CargoShip format
	uploadResult := &UploadResult{
		Location:     aws.ToString(result.Location), // #384: *string now
		Key:          archive.Key,
		ETag:         aws.ToString(result.ETag),
		UploadID:     aws.ToString(result.UploadID),
		Duration:     duration,
		Throughput:   throughput,
		StorageClass: types.StorageClass(archive.StorageClass),
	}

	t.logger.Info("optimized upload completed",
		"key", archive.Key,
		"size", size,
		"duration", duration,
		"throughput_mbps", throughput,
		"storage_class", archive.StorageClass)

	return uploadResult, nil
}

// Download performs an optimized CargoShip archive download
func (t *OptimizedTransporter) Download(ctx context.Context, key string) (io.ReadCloser, error) {
	if key == "" {
		return nil, fmt.Errorf("key cannot be empty")
	}

	input := &s3.GetObjectInput{
		Bucket: &t.config.Bucket,
		Key:    &key,
	}

	// Use optimized S3 client for download
	result, err := t.optimizer.GetObjectOptimized(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("optimized download failed: %w", err)
	}

	t.logger.Info("optimized download initiated", "key", key)
	return result.Body, nil
}

// DownloadRange performs an optimized range download
func (t *OptimizedTransporter) DownloadRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if key == "" {
		return nil, fmt.Errorf("key cannot be empty")
	}

	rangeHeader := fmt.Sprintf("bytes=%d-%d", offset, offset+length-1)
	input := &s3.GetObjectInput{
		Bucket: &t.config.Bucket,
		Key:    &key,
		Range:  &rangeHeader,
	}

	// Use optimized S3 client for range download
	result, err := t.optimizer.GetObjectOptimized(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("optimized range download failed: %w", err)
	}

	t.logger.Info("optimized range download initiated",
		"key", key,
		"offset", offset,
		"length", length)
	return result.Body, nil
}

// HeadObject gets object metadata using optimization
func (t *OptimizedTransporter) HeadObject(ctx context.Context, key string) (*s3.HeadObjectOutput, error) {
	if key == "" {
		return nil, fmt.Errorf("key cannot be empty")
	}

	input := &s3.HeadObjectInput{
		Bucket: &t.config.Bucket,
		Key:    &key,
	}

	// Use optimized S3 client for head operation
	result, err := t.optimizer.HeadObjectOptimized(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("optimized head object failed: %w", err)
	}

	return result, nil
}

// DeleteObject deletes an object using optimization
func (t *OptimizedTransporter) DeleteObject(ctx context.Context, key string) error {
	if key == "" {
		return fmt.Errorf("key cannot be empty")
	}

	input := &s3.DeleteObjectInput{
		Bucket: &t.config.Bucket,
		Key:    &key,
	}

	// Use optimized S3 client for delete operation
	_, err := t.optimizer.DeleteObjectOptimized(ctx, input)
	if err != nil {
		return fmt.Errorf("optimized delete failed: %w", err)
	}

	t.logger.Info("optimized delete completed", "key", key)
	return nil
}

// GetPerformanceMetrics returns performance metrics from the optimizer
func (t *OptimizedTransporter) GetPerformanceMetrics() *s3optimization.PerformanceMetrics {
	return t.optimizer.GetPerformanceMetrics()
}

// UpdateNetworkConditions updates network conditions for optimization
func (t *OptimizedTransporter) UpdateNetworkConditions(conditions *s3optimization.NetworkConditions) error {
	return t.optimizer.UpdateNetworkConditions(conditions)
}

// HealthCheck performs health check of the optimizer
func (t *OptimizedTransporter) HealthCheck(ctx context.Context) error {
	return t.optimizer.HealthCheck(ctx)
}

// Shutdown gracefully shuts down the optimized transporter
func (t *OptimizedTransporter) Shutdown(ctx context.Context) error {
	t.logger.Info("shutting down optimized transporter")
	return t.optimizer.Shutdown(ctx)
}

// GetOptimizationStats returns optimization effectiveness statistics
func (t *OptimizedTransporter) GetOptimizationStats() OptimizationStats {
	metrics := t.optimizer.GetPerformanceMetrics()

	return OptimizationStats{
		PerformanceImprovement: metrics.OptimizationRatio,
		BandwidthSavings:       metrics.BandwidthSavings,
		LatencyReduction:       metrics.LatencyReduction,
		BBRActivations:         metrics.BBRActivations,
		CubicAdjustments:       metrics.CubicAdjustments,
		TotalOptimizations:     metrics.BBRActivations + metrics.CubicAdjustments,
		AverageThroughput:      metrics.ThroughputMbps,
		OptimizationEnabled:    true,
	}
}

// OptimizationStats contains optimization effectiveness statistics
type OptimizationStats struct {
	PerformanceImprovement float64 `json:"performance_improvement"` // Ratio vs baseline
	BandwidthSavings       float64 `json:"bandwidth_savings"`       // Percentage saved
	LatencyReduction       float64 `json:"latency_reduction"`       // Percentage reduced
	BBRActivations         int64   `json:"bbr_activations"`         // Number of BBR activations
	CubicAdjustments       int64   `json:"cubic_adjustments"`       // Number of CUBIC adjustments
	TotalOptimizations     int64   `json:"total_optimizations"`     // Total optimization events
	AverageThroughput      float64 `json:"average_throughput"`      // Average throughput (Mbps)
	OptimizationEnabled    bool    `json:"optimization_enabled"`    // Whether optimization is active
}

// IsOptimizationEffective returns true if optimization is providing measurable benefits
func (s OptimizationStats) IsOptimizationEffective() bool {
	return s.OptimizationEnabled &&
		s.PerformanceImprovement > 1.1 && // At least 10% improvement
		s.TotalOptimizations > 0
}
