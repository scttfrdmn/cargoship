// Package s3 provides AWS S3 transport implementation for CargoShip
package s3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	tmtypes "github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/observability/tracing"
	"go.opentelemetry.io/otel/trace"
)

// Transporter implements S3-based transport for CargoShip
type Transporter struct {
	client   *s3.Client
	uploader *transfermanager.Client
	config   awsconfig.S3Config
	tracer   *tracing.S3Tracer // Optional: S3 operation tracer (Issue #155)
}

// Archive represents a CargoShip archive for upload
type Archive struct {
	Key             string                 // S3 object key
	Reader          io.Reader              // Archive content
	Size            int64                  // Archive size in bytes
	StorageClass    awsconfig.StorageClass // Target storage class
	Metadata        map[string]string      // Custom metadata
	OriginalSize    int64                  // Original uncompressed size
	CompressionType string                 // Compression algorithm used
	AccessPattern   string                 // Expected access pattern
	RetentionDays   int                    // Expected retention period

	// ContentEncoding, when non-empty, is set as the object's HTTP
	// `Content-Encoding` header (e.g. "zstd", "gzip") so a standards-conforming
	// reader — aws s3 cp, boto3, a browser fetch — knows to decode the body
	// (#353). It is an EXPLICIT signal a caller sets when it hands CargoShip a
	// body it has already content-encoded; it is deliberately NOT derived from
	// CompressionType. CargoShip's own chunk objects leave this empty on purpose:
	// a .tar.zst chunk is addressed by its key extension and read as raw bytes
	// (and, for format-2.1 random access, via byte-range GETs), so stamping
	// Content-Encoding on it would make HTTP clients auto-decompress the whole
	// object and break ranged reads. CompressionType remains a private
	// x-amz-meta-* annotation, unchanged.
	ContentEncoding string

	// Tagging, when non-empty, is the object's tag set in URL-encoded form
	// ("key=value&..."), sent as x-amz-tagging on the PutObject or
	// CreateMultipartUpload. The pipeline sets lifecycle.ChunkTagging on every
	// chunk so lifecycle templates can transition chunks and never manifests
	// (#1077). Left empty, the object is written untagged.
	Tagging string
}

// UploadResult contains the result of an S3 upload
type UploadResult struct {
	Location     string             // S3 URL
	Key          string             // S3 object key
	ETag         string             // S3 ETag
	UploadID     string             // Multipart upload ID (if used)
	Duration     time.Duration      // Upload duration
	Throughput   float64            // Upload throughput in MB/s
	StorageClass types.StorageClass // Actual storage class used
}

// NewTransporter creates a new S3 transporter
func NewTransporter(client *s3.Client, config awsconfig.S3Config) *Transporter {
	// #384: migrated off the deprecated feature/s3/manager Uploader to
	// feature/s3/transfermanager. transfermanager aborts a failed multipart upload
	// by default (no LeavePartsOnError knob) and manages its own part buffers (no
	// BufferProvider); part size and concurrency map directly.
	uploader := NewTransferClient(client, transferOptions(config))

	return &Transporter{
		client:   client,
		uploader: uploader,
		config:   config,
	}
}

// transferOptions are the transfermanager options config sets, shared by
// Transporter and OptimizedTransporter.
func transferOptions(config awsconfig.S3Config) func(*transfermanager.Options) {
	return func(o *transfermanager.Options) {
		o.PartSizeBytes = config.MultipartChunkSize
		o.Concurrency = config.Concurrency
		// #1493: the size at which an object goes multipart. It was validated
		// (5 MB-5 GB) and then read by nothing, so every object switched at
		// transfermanager's 16 MiB default. 0 keeps that default.
		o.MultipartUploadThreshold = config.MultipartThreshold
		// #522: transfermanager defaults to calculating a CRC32 on every upload,
		// which is ~5% of upload CPU and redundant with CargoShip's own per-archive
		// SHA-256 (#271) + verify-on-restore. Only compute a checksum when the API
		// requires it. TLS still protects bytes on the wire.
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
	}
}

// SetTracer sets the S3 tracer for distributed tracing (Issue #155)
func (t *Transporter) SetTracer(tracer *tracing.S3Tracer) {
	t.tracer = tracer
}

// putObjectInput builds the S3 PutObjectInput for an archive. Extracted from
// Upload so the header/metadata mapping — notably the #353 Content-Encoding
// rule — is unit-testable without a live S3 client.
func (t *Transporter) putObjectInput(archive Archive, storageClass types.StorageClass) *transfermanager.UploadObjectInput {
	input := &transfermanager.UploadObjectInput{
		Bucket: aws.String(t.config.Bucket),
		Key:    aws.String(archive.Key),
		Body:   archive.Reader,
		// #384: transfermanager has its own StorageClass enum with identical string
		// values (STANDARD, GLACIER, …), so a string cast preserves the class.
		StorageClass: tmtypes.StorageClass(string(storageClass)),
		Metadata:     t.buildMetadata(archive),
	}

	// #353: set the HTTP Content-Encoding header when the caller pre-encoded the
	// body, so standards-conforming readers decode it. Empty for CargoShip's own
	// chunks (see Archive.ContentEncoding) — CompressionType is NOT used here.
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

// Upload uploads an archive to S3 with intelligent storage class selection
func (t *Transporter) Upload(ctx context.Context, archive Archive) (*UploadResult, error) {
	startTime := time.Now()

	// Optimize storage class based on archive characteristics
	storageClass := t.optimizeStorageClass(archive)

	// Create S3 operation span if tracing enabled (Issue #155)
	var span trace.Span
	if t.tracer != nil {
		ctx, span = t.tracer.StartUploadSpan(ctx, t.config.Bucket, archive.Key, archive.Size)
		defer span.End()

		// Add transporter info and storage class
		t.tracer.AddTransporterInfo(span, "basic", t.config.Concurrency)
		t.tracer.AddStorageClass(span, string(storageClass))
	}

	// #2611: the figures below are of the bytes the body sent. A streamed
	// body, such as a pipeline chunk's, has no size until it is sent, and the
	// one the pipeline gave was the bytes before compression, or 0.
	var sent *sentCounter
	archive.Reader, sent = countSent(archive.Reader)

	// Prepare upload input (extracted for unit testing — see putObjectInput).
	input := t.putObjectInput(archive, storageClass)

	// Perform upload
	result, err := t.uploader.UploadObject(ctx, input)
	if err != nil {
		// Record error in span
		if span != nil && t.tracer != nil {
			t.tracer.RecordError(span, err)
		}
		return nil, fmt.Errorf("failed to upload archive to s3://%s/%s (%d bytes read, storage class: %s): %w",
			t.config.Bucket, archive.Key, sent.sent(), storageClass, err)
	}

	duration := time.Since(startTime)
	size := storedSize(result, sent)
	throughput := float64(size) / duration.Seconds() / (1024 * 1024) // MB/s

	// Record success and metrics in span
	if span != nil && t.tracer != nil {
		t.tracer.RecordSuccess(span)
		// #2611: the span started with archive.Size, which a streamed body
		// doesn't have; it is the bytes sent once they are known.
		span.SetAttributes(tracing.AttrFileSize.Int64(size))
		t.tracer.AddUploadMetrics(span, size, duration.Milliseconds(), throughput)
	}

	return &UploadResult{
		// #384: transfermanager returns *string for these (manager returned string).
		Location:     aws.ToString(result.Location),
		Key:          archive.Key,
		ETag:         aws.ToString(result.ETag),
		UploadID:     aws.ToString(result.UploadID),
		Duration:     duration,
		Throughput:   throughput,
		StorageClass: storageClass,
	}, nil
}

// sentCounter counts the bytes of an upload's body that were read (#2611),
// each once, however often they are read: a seek back and a read again, as
// a retry of a part could do, counts nothing again, and nor does a ReadAt of
// a range already read. The transfer manager of aws-sdk-go-v2's
// feature/s3/transfermanager v0.6.2 reads the body once, in order, into the
// parts it sends, and seeks it only to learn its length, so this is the size
// of the object it stored.
type sentCounter struct {
	r io.Reader

	mu sync.Mutex
	at int64      // the offset of the next Read
	rs [][2]int64 // the ranges read, sorted, none overlapping or touching
	n  int64      // the bytes rs covers
}

// read reads the body, at the offset its last Read or Seek left.
func (c *sentCounter) read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.add(c.at, c.at+int64(n))
	c.at += int64(n)
	return n, err
}

// seek seeks s, the body, and follows where it leaves the next Read.
func (c *sentCounter) seek(s io.Seeker, offset int64, whence int) (int64, error) {
	at, err := s.Seek(offset, whence)
	if err == nil {
		c.mu.Lock()
		c.at = at
		c.mu.Unlock()
	}
	return at, err
}

// readAt reads ra, the body, at off, as a body read in parts at once is.
func (c *sentCounter) readAt(ra io.ReaderAt, p []byte, off int64) (int, error) {
	n, err := ra.ReadAt(p, off)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.add(off, off+int64(n))
	return n, err
}

// add records the range [from, to) as read. c.mu is held.
func (c *sentCounter) add(from, to int64) {
	if to <= from {
		return
	}
	// The first range that ends at or after from: a body read in order
	// extends the last one.
	i := sort.Search(len(c.rs), func(i int) bool { return c.rs[i][1] >= from })
	j := i
	for ; j < len(c.rs) && c.rs[j][0] <= to; j++ {
		// Compared by hand: this package's max (adaptive.go) is of ints,
		// and hides the builtin.
		if c.rs[j][0] < from {
			from = c.rs[j][0]
		}
		if c.rs[j][1] > to {
			to = c.rs[j][1]
		}
		c.n -= c.rs[j][1] - c.rs[j][0]
	}
	c.rs = slices.Replace(c.rs, i, j, [2]int64{from, to})
	c.n += to - from
}

// sent is the bytes of the body read, each once.
func (c *sentCounter) sent() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

// The bodies countSent returns, one for each of the interfaces the body
// has of io.Seeker and io.ReaderAt, so a caller, such as the transfer
// manager, finds the ones it has and no others.
type (
	sentReader        struct{ c *sentCounter }
	seekingSentReader struct {
		sentReader
		s io.Seeker
	}
	sentReaderAt struct {
		sentReader
		ra io.ReaderAt
	}
	seekingSentReaderAt struct {
		seekingSentReader
		ra io.ReaderAt
	}
)

func (r sentReader) Read(p []byte) (int, error) { return r.c.read(p) }

func (r seekingSentReader) Seek(offset int64, whence int) (int64, error) {
	return r.c.seek(r.s, offset, whence)
}

func (r sentReaderAt) ReadAt(p []byte, off int64) (int, error) { return r.c.readAt(r.ra, p, off) }

func (r seekingSentReaderAt) ReadAt(p []byte, off int64) (int, error) {
	return r.c.readAt(r.ra, p, off)
}

// countSent returns r as a body whose reads c counts, and c. It can seek or
// read at an offset if r can (#2611's review): the transfer manager seeks a
// body to learn its length, and a body that can't be read at an offset isn't
// made to seem to be. A nil r is returned as it is, with a counter of none.
func countSent(r io.Reader) (io.Reader, *sentCounter) {
	c := &sentCounter{r: r}
	if r == nil {
		return nil, c
	}
	base := sentReader{c}
	s, seeks := r.(io.Seeker)
	ra, readsAt := r.(io.ReaderAt)
	if seeks {
		// The offsets of a Seek and a ReadAt are the body's, so a Read is
		// counted at the one it starts at. One that can't say reads from 0.
		if at, err := s.Seek(0, io.SeekCurrent); err == nil {
			c.at = at
		}
	}
	switch {
	case seeks && readsAt:
		return seekingSentReaderAt{seekingSentReader{base, s}, ra}, c
	case seeks:
		return seekingSentReader{base, s}, c
	case readsAt:
		return sentReaderAt{base, ra}, c
	}
	return base, c
}

// storedSize is the size of the object an upload that succeeded stored: the
// transfer manager's, the bytes its single PUT or its parts sent, or, if it
// gives none, the bytes read of the body, each once (#2611's review).
func storedSize(out *transfermanager.UploadObjectOutput, c *sentCounter) int64 {
	if out != nil && out.ContentLength != nil {
		return *out.ContentLength
	}
	return c.sent()
}

// optimizeStorageClass selects the optimal storage class based on archive characteristics
func (t *Transporter) optimizeStorageClass(archive Archive) types.StorageClass {
	// An explicitly requested class is a decision the caller already made, so it
	// wins over both the configured default and the heuristics below (which are
	// for archives that express an intent via AccessPattern/RetentionDays rather
	// than naming a class). Without this, a per-object StorageClass is silently
	// ignored on this path while OptimizedTransporter honours it — see #352.
	if archive.StorageClass != "" {
		return types.StorageClass(archive.StorageClass)
	}

	// Use configured default if no optimization criteria
	if archive.AccessPattern == "" && archive.RetentionDays == 0 {
		return types.StorageClass(t.config.StorageClass)
	}

	// Deep Archive for long-term archival with no expected access
	if archive.AccessPattern == "archive" && archive.RetentionDays > 365 {
		return types.StorageClassDeepArchive
	}

	// Glacier for long-term storage with rare access
	if archive.RetentionDays > 90 || archive.AccessPattern == "rare" {
		return types.StorageClassGlacier
	}

	// Standard-IA for infrequent access
	if archive.AccessPattern == "infrequent" {
		return types.StorageClassStandardIa
	}

	// Intelligent Tiering for unknown access patterns
	if archive.AccessPattern == "unknown" || archive.AccessPattern == "" {
		return types.StorageClassIntelligentTiering
	}

	// Default to Standard for frequent access
	return types.StorageClassStandard
}

// buildMetadata creates S3 metadata from archive information
func (t *Transporter) buildMetadata(archive Archive) map[string]string {
	metadata := make(map[string]string)

	// Copy custom metadata
	for k, v := range archive.Metadata {
		metadata[k] = v
	}

	// Add CargoShip-specific metadata
	metadata["cargoship-original-size"] = strconv.FormatInt(archive.OriginalSize, 10)
	metadata["cargoship-compression-type"] = archive.CompressionType
	metadata["cargoship-created-by"] = "cargoship"
	metadata["cargoship-upload-time"] = time.Now().UTC().Format(time.RFC3339)

	if archive.AccessPattern != "" {
		metadata["cargoship-access-pattern"] = archive.AccessPattern
	}

	if archive.RetentionDays > 0 {
		metadata["cargoship-retention-days"] = strconv.Itoa(archive.RetentionDays)
	}

	return metadata
}

// Exists checks if an object exists in S3
func (t *Transporter) Exists(ctx context.Context, key string) (bool, error) {
	_, err := t.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(t.config.Bucket),
		Key:    aws.String(key),
	})

	if err != nil {
		// Check if it's a "not found" error
		var notFound *types.NotFound
		if errors.As(err, &notFound) {
			return false, nil
		}
		return false, fmt.Errorf("failed to check if object exists at s3://%s/%s: %w", t.config.Bucket, key, err)
	}

	return true, nil
}

// GetObjectInfo retrieves metadata about an object
func (t *Transporter) GetObjectInfo(ctx context.Context, key string) (*s3.HeadObjectOutput, error) {
	output, err := t.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(t.config.Bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get object info for s3://%s/%s: %w", t.config.Bucket, key, err)
	}
	return output, nil
}

// GetConfig returns the current transport configuration
func (t *Transporter) GetConfig() awsconfig.S3Config {
	return t.config
}

// Compile-time check that Transporter implements BasicTransporter interface
var _ BasicTransporter = (*Transporter)(nil)
