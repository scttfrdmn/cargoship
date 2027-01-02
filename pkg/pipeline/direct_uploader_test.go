package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// Mock S3 client for testing
type mockS3Client struct {
	mu             sync.Mutex
	putObjectCalls int
	failAfter      int // Fail after N calls (for retry testing)
	last           *s3.PutObjectInput
}

func (m *mockS3Client) PutObject(ctx context.Context, input *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	m.mu.Lock()
	m.putObjectCalls++
	calls := m.putObjectCalls
	m.last = input
	m.mu.Unlock()

	if m.failAfter > 0 && calls <= m.failAfter {
		return nil, &mockError{message: "simulated upload failure"}
	}
	// Consume the body as a real S3 client would, so a TeeReader wrapping it
	// (CSH-SEC-002 checksum) actually sees the bytes.
	if input.Body != nil {
		_, _ = io.Copy(io.Discard, input.Body)
	}
	return &s3.PutObjectOutput{}, nil
}

// captureBuilder records the args of the last RecordDirect call.
type captureBuilder struct {
	mu           sync.Mutex
	path, s3Key  string
	checksum     string
	contentHash  string
	mode         uint32
	updateCalled bool
}

func (c *captureBuilder) RecordDirect(path string, r manifest.DirectFileRecord) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.path, c.s3Key, c.checksum, c.updateCalled = path, r.S3Key, r.Checksum, true
	c.contentHash, c.mode = r.ContentHash, r.Mode
}

// Multipart upload methods (not used by DirectUploaderStage but required by interface)
func (m *mockS3Client) CreateMultipartUpload(ctx context.Context, input *s3.CreateMultipartUploadInput, opts ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error) {
	return &s3.CreateMultipartUploadOutput{}, nil
}

func (m *mockS3Client) UploadPart(ctx context.Context, input *s3.UploadPartInput, opts ...func(*s3.Options)) (*s3.UploadPartOutput, error) {
	return &s3.UploadPartOutput{}, nil
}

func (m *mockS3Client) CompleteMultipartUpload(ctx context.Context, input *s3.CompleteMultipartUploadInput, opts ...func(*s3.Options)) (*s3.CompleteMultipartUploadOutput, error) {
	return &s3.CompleteMultipartUploadOutput{}, nil
}

func (m *mockS3Client) AbortMultipartUpload(ctx context.Context, input *s3.AbortMultipartUploadInput, opts ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error) {
	return &s3.AbortMultipartUploadOutput{}, nil
}

func (m *mockS3Client) GetPutObjectCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.putObjectCalls
}

type mockError struct {
	message string
}

func (e *mockError) Error() string {
	return e.message
}

func TestDirectUploaderStage_BasicUpload(t *testing.T) {
	ctx := context.Background()

	// Create temporary test file
	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "test.txt")
	content := []byte("test content")
	if err := os.WriteFile(testFile, content, 0644); err != nil {
		t.Fatalf("Failed to create test file: %v", err)
	}

	// Create mock S3 client
	mockClient := &mockS3Client{}

	// Create channels
	input := make(chan *Job, 1)
	output := make(chan *Job, 1)

	// Create direct uploader with adaptive disabled to avoid goroutine leaks
	config := &DirectUploaderConfig{
		S3Client:   mockClient,
		Bucket:     "test-bucket",
		UploadID:   "u",
		Prefix:     "test-prefix",
		Workers:    4,
		MaxRetries: 3,
		RetryDelay: 10 * time.Millisecond,
	}

	// Create worker pool with adaptive disabled
	poolConfig := &AdaptiveWorkerPoolConfig{
		InitialWorkers: 4,
		MaxWorkers:     4,
		EnableAdaptive: false, // Disable adaptive to avoid goroutine leak
	}
	config.WorkerPool = NewAdaptiveWorkerPool(ctx, poolConfig)

	uploader, err := NewDirectUploaderStage(config, input, output)
	if err != nil {
		t.Fatalf("Failed to create direct uploader: %v", err)
	}

	// Start uploader
	if err := uploader.Start(ctx); err != nil {
		t.Fatalf("Failed to start uploader: %v", err)
	}

	// Send job with test file
	job := &Job{
		ID: 1,
		Chunk: chunking.Chunk{
			ID: 1,
			Files: []chunking.File{
				{
					Path: testFile,
					Size: int64(len(content)),
				},
			},
			TotalSize: int64(len(content)),
		},
	}

	input <- job
	close(input)

	// The uploader closes output once it is done (#2805): stopped after a
	// sleep, it may not be.
	drainUntilClosed(t, output)
	_ = uploader.Stop()

	// Verify upload was called
	if mockClient.GetPutObjectCalls() != 1 {
		t.Errorf("Expected 1 PutObject call, got %d", mockClient.GetPutObjectCalls())
	}

	// Verify stats
	stats := uploader.Stats()
	if stats.JobsProcessed != 1 {
		t.Errorf("Expected 1 job processed, got %d", stats.JobsProcessed)
	}

	if uploader.GetUploadedFiles() != 1 {
		t.Errorf("Expected 1 file uploaded, got %d", uploader.GetUploadedFiles())
	}

	if uploader.GetUploadedBytes() != int64(len(content)) {
		t.Errorf("Expected %d bytes uploaded, got %d", len(content), uploader.GetUploadedBytes())
	}
}

func TestDirectUploaderStage_MultipleFiles(t *testing.T) {
	ctx := context.Background()

	// Create temporary test files
	tmpDir := t.TempDir()
	const numFiles = 10
	var testFiles []chunking.File
	var totalSize int64

	for i := 0; i < numFiles; i++ {
		testFile := filepath.Join(tmpDir, filepath.Base(t.Name())+"-"+string(rune('0'+i))+".txt")
		content := []byte("test content " + string(rune('0'+i)))
		if err := os.WriteFile(testFile, content, 0644); err != nil {
			t.Fatalf("Failed to create test file %d: %v", i, err)
		}
		testFiles = append(testFiles, chunking.File{
			Path: testFile,
			Size: int64(len(content)),
		})
		totalSize += int64(len(content))
	}

	// Create mock S3 client
	mockClient := &mockS3Client{}

	// Create channels
	input := make(chan *Job, 1)
	output := make(chan *Job, 10)

	// Create direct uploader with adaptive disabled to avoid goroutine leaks
	config := &DirectUploaderConfig{
		S3Client:   mockClient,
		Bucket:     "test-bucket",
		UploadID:   "u",
		Workers:    4,
		MaxRetries: 3,
	}

	// Create worker pool with adaptive disabled
	poolConfig := &AdaptiveWorkerPoolConfig{
		InitialWorkers: 4,
		MaxWorkers:     4,
		EnableAdaptive: false, // Disable adaptive to avoid goroutine leak
	}
	config.WorkerPool = NewAdaptiveWorkerPool(ctx, poolConfig)

	uploader, err := NewDirectUploaderStage(config, input, output)
	if err != nil {
		t.Fatalf("Failed to create direct uploader: %v", err)
	}

	// Start uploader
	if err := uploader.Start(ctx); err != nil {
		t.Fatalf("Failed to start uploader: %v", err)
	}

	// Send job with multiple files
	job := &Job{
		ID: 1,
		Chunk: chunking.Chunk{
			ID:        1,
			Files:     testFiles,
			TotalSize: totalSize,
		},
	}

	input <- job
	close(input)

	// Wait for completion via output channel
	select {
	case <-output:
		// Job completed successfully
	case <-time.After(2 * time.Second):
		t.Fatal("Timeout waiting for upload completion")
	}
	_ = uploader.Stop()

	// Verify all files were uploaded
	if mockClient.GetPutObjectCalls() != numFiles {
		t.Errorf("Expected %d PutObject calls, got %d", numFiles, mockClient.GetPutObjectCalls())
	}

	if uploader.GetUploadedFiles() != numFiles {
		t.Errorf("Expected %d files uploaded, got %d", numFiles, uploader.GetUploadedFiles())
	}

	if uploader.GetUploadedBytes() != totalSize {
		t.Errorf("Expected %d bytes uploaded, got %d", totalSize, uploader.GetUploadedBytes())
	}
}

func TestDirectUploaderStage_RetryLogic(t *testing.T) {
	ctx := context.Background()

	// Create temporary test file
	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "test.txt")
	content := []byte("test content")
	if err := os.WriteFile(testFile, content, 0644); err != nil {
		t.Fatalf("Failed to create test file: %v", err)
	}

	// Create mock S3 client that fails first 2 attempts
	mockClient := &mockS3Client{
		failAfter: 2, // Fail first 2 attempts, succeed on 3rd
	}

	// Create channels
	input := make(chan *Job, 1)
	output := make(chan *Job, 1)

	// Create direct uploader with retries and adaptive disabled to avoid goroutine leaks
	config := &DirectUploaderConfig{
		S3Client:   mockClient,
		Bucket:     "test-bucket",
		UploadID:   "u",
		Workers:    1,
		MaxRetries: 3,
		RetryDelay: 10 * time.Millisecond,
	}

	// Create worker pool with adaptive disabled
	poolConfig := &AdaptiveWorkerPoolConfig{
		InitialWorkers: 1,
		MaxWorkers:     1,
		EnableAdaptive: false, // Disable adaptive to avoid goroutine leak
	}
	config.WorkerPool = NewAdaptiveWorkerPool(ctx, poolConfig)

	uploader, err := NewDirectUploaderStage(config, input, output)
	if err != nil {
		t.Fatalf("Failed to create direct uploader: %v", err)
	}

	// Start uploader
	if err := uploader.Start(ctx); err != nil {
		t.Fatalf("Failed to start uploader: %v", err)
	}

	// Send job
	job := &Job{
		ID: 1,
		Chunk: chunking.Chunk{
			ID: 1,
			Files: []chunking.File{
				{
					Path: testFile,
					Size: int64(len(content)),
				},
			},
		},
	}

	input <- job
	close(input)

	// The uploader closes output once it is done, retries included
	// (#2805): stopped after a sleep, it may not be.
	drainUntilClosed(t, output)
	_ = uploader.Stop()

	// Verify upload succeeded after retries
	if mockClient.GetPutObjectCalls() != 3 {
		t.Errorf("Expected 3 PutObject calls (2 failures + 1 success), got %d", mockClient.GetPutObjectCalls())
	}

	if uploader.GetUploadedFiles() != 1 {
		t.Errorf("Expected 1 file uploaded after retries, got %d", uploader.GetUploadedFiles())
	}
}

func TestDirectUploaderStage_Configuration(t *testing.T) {
	ctx := context.Background()

	// Test nil config
	_, err := NewDirectUploaderStage(nil, nil, nil)
	if err == nil {
		t.Error("Expected error for nil config")
	}

	// Test nil S3 client
	config := &DirectUploaderConfig{
		Bucket:   "test-bucket",
		UploadID: "u",
	}
	_, err = NewDirectUploaderStage(config, nil, nil)
	if err == nil {
		t.Error("Expected error for nil S3 client")
	}

	// Test empty bucket
	mockClient := &mockS3Client{}
	config = &DirectUploaderConfig{
		S3Client: mockClient,
	}
	_, err = NewDirectUploaderStage(config, nil, nil)
	if err == nil {
		t.Error("Expected error for empty bucket")
	}

	// #3168: no upload ID, no root to key a file under (buildS3Key).
	config = &DirectUploaderConfig{
		S3Client: mockClient,
		Bucket:   "test-bucket",
	}
	_, err = NewDirectUploaderStage(config, nil, nil)
	if err == nil || err.Error() != "upload ID cannot be empty" {
		t.Errorf("Expected the refusal of an empty upload ID, got %v", err)
	}

	// Test defaults
	config = &DirectUploaderConfig{
		S3Client: mockClient,
		Bucket:   "test-bucket",
		UploadID: "u",
	}

	// Create worker pool with adaptive disabled to avoid goroutine leak
	poolConfig := &AdaptiveWorkerPoolConfig{
		InitialWorkers: 256,
		MaxWorkers:     256,
		EnableAdaptive: false,
	}
	config.WorkerPool = NewAdaptiveWorkerPool(ctx, poolConfig)

	input := make(chan *Job)
	output := make(chan *Job)

	uploader, err := NewDirectUploaderStage(config, input, output)
	if err != nil {
		t.Fatalf("Failed to create uploader: %v", err)
	}
	defer func() {
		_ = uploader.Stop()
	}()

	if uploader.config.Workers != 256 {
		t.Errorf("Expected default workers 256, got %d", uploader.config.Workers)
	}

	if uploader.config.MaxRetries != 3 {
		t.Errorf("Expected default max retries 3, got %d", uploader.config.MaxRetries)
	}

	if uploader.config.RetryDelay != time.Second {
		t.Errorf("Expected default retry delay 1s, got %v", uploader.config.RetryDelay)
	}
}

func TestDirectUploaderStage_AdaptiveWorkerPool(t *testing.T) {
	ctx := context.Background()

	// Create mock S3 client
	mockClient := &mockS3Client{}

	// Create adaptive worker pool
	poolConfig := &AdaptiveWorkerPoolConfig{
		InitialWorkers: 2,
		MaxWorkers:     16,
		EnableAdaptive: true,
	}
	pool := NewAdaptiveWorkerPool(ctx, poolConfig)

	// Create channels
	input := make(chan *Job, 1)
	output := make(chan *Job, 1)

	// Create direct uploader with custom pool
	config := &DirectUploaderConfig{
		S3Client:   mockClient,
		Bucket:     "test-bucket",
		UploadID:   "u",
		WorkerPool: pool,
	}

	uploader, err := NewDirectUploaderStage(config, input, output)
	if err != nil {
		t.Fatalf("Failed to create direct uploader: %v", err)
	}

	// Verify pool is used
	if uploader.pool != pool {
		t.Error("Expected custom worker pool to be used")
	}

	// Start uploader
	if err := uploader.Start(ctx); err != nil {
		t.Fatalf("Failed to start uploader: %v", err)
	}

	close(input)
	_ = uploader.Stop()

	// Stop the custom pool to avoid goroutine leak
	pool.Stop()
}

func TestDirectUploaderStage_BuildS3Key(t *testing.T) {
	ctx := context.Background()
	mockClient := &mockS3Client{}

	// Create worker pool with adaptive disabled to avoid goroutine leak
	poolConfig := &AdaptiveWorkerPoolConfig{
		InitialWorkers: 4,
		MaxWorkers:     4,
		EnableAdaptive: false,
	}

	// Test without prefix
	config := &DirectUploaderConfig{
		S3Client:   mockClient,
		Bucket:     "test-bucket",
		UploadID:   "u",
		WorkerPool: NewAdaptiveWorkerPool(ctx, poolConfig),
	}

	input := make(chan *Job)
	output := make(chan *Job)

	uploader, err := NewDirectUploaderStage(config, input, output)
	if err != nil {
		t.Fatalf("Failed to create uploader: %v", err)
	}
	defer func() {
		_ = uploader.Stop()
	}()

	key := uploader.buildS3Key("/path/to/file.txt")
	expected := "uploads/u/files/file.txt"
	if key != expected {
		t.Errorf("Expected key %s, got %s", expected, key)
	}

	// Test with prefix
	config.Prefix = "my-prefix"
	config.WorkerPool = NewAdaptiveWorkerPool(ctx, poolConfig)
	uploader2, err := NewDirectUploaderStage(config, input, output)
	if err != nil {
		t.Fatalf("Failed to create uploader: %v", err)
	}
	defer func() {
		_ = uploader2.Stop()
	}()

	key = uploader2.buildS3Key("/path/to/file.txt")
	expected = "my-prefix/uploads/u/files/file.txt"
	if key != expected {
		t.Errorf("Expected key %s, got %s", expected, key)
	}
}

func BenchmarkDirectUploaderStage_SingleFile(b *testing.B) {
	ctx := context.Background()

	// Create temporary test file
	tmpDir := b.TempDir()
	testFile := filepath.Join(tmpDir, "test.txt")
	content := make([]byte, 1024*1024) // 1MB
	if err := os.WriteFile(testFile, content, 0644); err != nil {
		b.Fatalf("Failed to create test file: %v", err)
	}

	// Create mock S3 client
	mockClient := &mockS3Client{}

	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		input := make(chan *Job, 1)
		output := make(chan *Job, 1)

		config := &DirectUploaderConfig{
			S3Client:   mockClient,
			Bucket:     "test-bucket",
			UploadID:   "u",
			Workers:    256,
			MaxRetries: 1,
		}

		uploader, _ := NewDirectUploaderStage(config, input, output)
		_ = uploader.Start(ctx)

		job := &Job{
			ID: 1,
			Chunk: chunking.Chunk{
				Files: []chunking.File{{Path: testFile, Size: int64(len(content))}},
			},
		}

		input <- job
		close(input)

		time.Sleep(10 * time.Millisecond)
		_ = uploader.Stop()
	}
}

func BenchmarkDirectUploaderStage_MultipleFiles(b *testing.B) {
	ctx := context.Background()

	// Create temporary test files
	tmpDir := b.TempDir()
	const numFiles = 100
	var testFiles []chunking.File

	for i := 0; i < numFiles; i++ {
		testFile := filepath.Join(tmpDir, "test-"+string(rune('0'+i%10))+".txt")
		content := make([]byte, 10*1024) // 10KB each
		if err := os.WriteFile(testFile, content, 0644); err != nil {
			b.Fatalf("Failed to create test file: %v", err)
		}
		testFiles = append(testFiles, chunking.File{
			Path: testFile,
			Size: int64(len(content)),
		})
	}

	// Create mock S3 client
	mockClient := &mockS3Client{}

	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		input := make(chan *Job, 1)
		output := make(chan *Job, 100)

		config := &DirectUploaderConfig{
			S3Client:   mockClient,
			Bucket:     "test-bucket",
			UploadID:   "u",
			Workers:    256,
			MaxRetries: 1,
		}

		uploader, _ := NewDirectUploaderStage(config, input, output)
		_ = uploader.Start(ctx)

		job := &Job{
			ID:    1,
			Chunk: chunking.Chunk{Files: testFiles},
		}

		input <- job
		close(input)

		time.Sleep(100 * time.Millisecond)
		_ = uploader.Stop()
	}
}

// TestDirectUploaderStage_BuildS3Key_PreservesRelativePath guards #480: two files
// with the same basename in different directories must get DISTINCT keys, or the
// second silently overwrites the first in S3 and restore returns the wrong bytes.
func TestDirectUploaderStage_BuildS3Key_PreservesRelativePath(t *testing.T) {
	ctx := context.Background()
	poolConfig := &AdaptiveWorkerPoolConfig{InitialWorkers: 2, MaxWorkers: 2, EnableAdaptive: false}
	config := &DirectUploaderConfig{
		S3Client:   &mockS3Client{},
		Bucket:     "b",
		Prefix:     "p",
		UploadID:   "u",
		SourcePath: "/src/root",
		WorkerPool: NewAdaptiveWorkerPool(ctx, poolConfig),
	}
	up, err := NewDirectUploaderStage(config, make(chan *Job), make(chan *Job))
	if err != nil {
		t.Fatalf("create uploader: %v", err)
	}
	defer func() { _ = up.Stop() }()

	a := up.buildS3Key("/src/root/dirA/README.md")
	b := up.buildS3Key("/src/root/dirB/README.md")
	if a != "p/uploads/u/files/dirA/README.md" {
		t.Errorf("dirA key = %q, want p/uploads/u/files/dirA/README.md", a)
	}
	if b != "p/uploads/u/files/dirB/README.md" {
		t.Errorf("dirB key = %q, want p/uploads/u/files/dirB/README.md", b)
	}
	if a == b {
		t.Fatalf("same-basename files collided on one key %q", a)
	}

	// A file outside the source root falls back to the basename.
	if out := up.buildS3Key("/elsewhere/x.txt"); out != "p/uploads/u/files/x.txt" {
		t.Errorf("fallback key = %q, want p/uploads/u/files/x.txt", out)
	}
}

// TestDirectUploaderStage_UploadIDIsolatesKeys is the #591 regression: direct
// uploads must key objects under uploads/<uploadID>/ so two uploads of the SAME
// relative path to the SAME bucket/prefix get DISTINCT keys. Without this the
// second upload silently overwrites the first, and restoring the first upload's
// manifest returns the second upload's bytes.
func TestDirectUploaderStage_UploadIDIsolatesKeys(t *testing.T) {
	ctx := context.Background()
	poolConfig := &AdaptiveWorkerPoolConfig{InitialWorkers: 2, MaxWorkers: 2, EnableAdaptive: false}
	mk := func(uploadID string) *DirectUploaderStage {
		cfg := &DirectUploaderConfig{
			S3Client:   &mockS3Client{},
			Bucket:     "b",
			Prefix:     "p",
			UploadID:   uploadID,
			SourcePath: "/src/root",
			WorkerPool: NewAdaptiveWorkerPool(ctx, poolConfig),
		}
		up, err := NewDirectUploaderStage(cfg, make(chan *Job), make(chan *Job))
		if err != nil {
			t.Fatalf("create uploader: %v", err)
		}
		return up
	}
	up1 := mk("20260101-aaaa")
	defer func() { _ = up1.Stop() }()
	up2 := mk("20260102-bbbb")
	defer func() { _ = up2.Stop() }()

	k1 := up1.buildS3Key("/src/root/data/report.csv")
	k2 := up2.buildS3Key("/src/root/data/report.csv")

	// #1020: under the files/ segment, clear of the upload's manifest objects.
	if k1 != "p/uploads/20260101-aaaa/files/data/report.csv" {
		t.Errorf("upload1 key = %q, want p/uploads/20260101-aaaa/files/data/report.csv", k1)
	}
	if k2 != "p/uploads/20260102-bbbb/files/data/report.csv" {
		t.Errorf("upload2 key = %q, want p/uploads/20260102-bbbb/files/data/report.csv", k2)
	}
	// A root-level file named like the manifest can't take the manifest's key.
	if k := up1.buildS3Key("/src/root/manifest.json.gz"); k != "p/uploads/20260101-aaaa/files/manifest.json.gz" {
		t.Errorf("manifest-named file key = %q, want it under files/", k)
	}
	if k1 == k2 {
		t.Fatalf("same relative path from two uploads collided on one key %q (silent overwrite)", k1)
	}
}

// TestDirectUploaderStage_WriterIsolatesKeys is the #520 cross-writer regression:
// with the writer segment folded into Prefix (via WriterPrefix, as the CLI does),
// two different writers backing up the SAME relative path — even with the same
// upload id — get distinct keys under writers/<id>/, so a fleet sharing one bucket
// never collides. Absent a writer id, the key is byte-identical to the pre-#520 layout.
func TestDirectUploaderStage_WriterIsolatesKeys(t *testing.T) {
	ctx := context.Background()
	poolConfig := &AdaptiveWorkerPoolConfig{InitialWorkers: 2, MaxWorkers: 2, EnableAdaptive: false}
	mk := func(writerID string) *DirectUploaderStage {
		cfg := &DirectUploaderConfig{
			S3Client:   &mockS3Client{},
			Bucket:     "b",
			Prefix:     WriterPrefix("p", writerID), // fold once, exactly as the CLI entrypoint does
			UploadID:   "20260101-aaaa",             // same upload id on purpose
			SourcePath: "/src/root",
			WorkerPool: NewAdaptiveWorkerPool(ctx, poolConfig),
		}
		up, err := NewDirectUploaderStage(cfg, make(chan *Job), make(chan *Job))
		if err != nil {
			t.Fatalf("create uploader: %v", err)
		}
		return up
	}
	up1 := mk("lab-nas-1")
	defer func() { _ = up1.Stop() }()
	up2 := mk("lab-nas-2")
	defer func() { _ = up2.Stop() }()

	k1 := up1.buildS3Key("/src/root/data/report.csv")
	k2 := up2.buildS3Key("/src/root/data/report.csv")
	if k1 != "p/writers/lab-nas-1/uploads/20260101-aaaa/files/data/report.csv" {
		t.Errorf("writer1 key = %q", k1)
	}
	if k2 != "p/writers/lab-nas-2/uploads/20260101-aaaa/files/data/report.csv" {
		t.Errorf("writer2 key = %q", k2)
	}
	if k1 == k2 {
		t.Fatalf("two writers collided on one key %q (cross-writer overwrite)", k1)
	}

	// Legacy (no writer id): no writers/ segment, as before #520.
	legacy := mk("")
	defer func() { _ = legacy.Stop() }()
	if got := legacy.buildS3Key("/src/root/data/report.csv"); got != "p/uploads/20260101-aaaa/files/data/report.csv" {
		t.Errorf("legacy key = %q, want p/uploads/20260101-aaaa/files/data/report.csv", got)
	}
}

// TestDirectUploaderStage_RecordsChecksum is the CSH-SEC-002 regression: direct
// mode must record each file's SHA-256 in the manifest (matching packed mode),
// and must omit it only when FileChecksums is disabled.
func TestDirectUploaderStage_RecordsChecksum(t *testing.T) {
	content := []byte("integrity matters in direct mode too")
	sum := sha256.Sum256(content)
	want := hex.EncodeToString(sum[:])

	run := func(fileChecksums bool) *captureBuilder {
		ctx := context.Background()
		tmpDir := t.TempDir()
		testFile := filepath.Join(tmpDir, "sub", "data.bin")
		if err := os.MkdirAll(filepath.Dir(testFile), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(testFile, content, 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		builder := &captureBuilder{}
		input := make(chan *Job, 1)
		output := make(chan *Job, 1)
		config := &DirectUploaderConfig{
			S3Client: &mockS3Client{}, Bucket: "b", UploadID: "u", SourcePath: tmpDir,
			FileChecksums: fileChecksums, ManifestBuilder: builder,
			Workers: 2, MaxRetries: 2, RetryDelay: time.Millisecond,
			WorkerPool: NewAdaptiveWorkerPool(ctx, &AdaptiveWorkerPoolConfig{
				InitialWorkers: 2, MaxWorkers: 2, EnableAdaptive: false,
			}),
		}
		up, err := NewDirectUploaderStage(config, input, output)
		if err != nil {
			t.Fatalf("new: %v", err)
		}
		if err := up.Start(ctx); err != nil {
			t.Fatalf("start: %v", err)
		}
		input <- &Job{ID: 1, Chunk: chunking.Chunk{ID: 1, Files: []chunking.File{
			{Path: testFile, Size: int64(len(content))},
		}}}
		close(input)
		<-output
		_ = up.Stop()
		return builder
	}

	on := run(true)
	if !on.updateCalled {
		t.Fatal("builder was not updated")
	}
	if on.checksum != want {
		t.Errorf("FileChecksums=true: checksum = %q, want %q (CSH-SEC-002)", on.checksum, want)
	}

	off := run(false)
	if !off.updateCalled {
		t.Fatal("builder was not updated (checksums off)")
	}
	if off.checksum != "" {
		t.Errorf("FileChecksums=false: checksum = %q, want empty", off.checksum)
	}

	// #987: the MD5 for DVC is taken in the same pass, under the same setting.
	if want := md5Hex(content); on.contentHash != want {
		t.Errorf("FileChecksums=true: content hash = %q, want %q", on.contentHash, want)
	}
	if off.contentHash != "" {
		t.Errorf("FileChecksums=false: content hash = %q, want empty", off.contentHash)
	}
}
