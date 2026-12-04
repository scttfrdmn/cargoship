package s3

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockGlacierClient implements GlacierS3Client for testing.
//
// WaitForRestore polls HeadObject from its own goroutine while tests mutate the
// canned responses (e.g. flipping a key to "restored" mid-poll), so all access
// to the shared maps is guarded by mu. HeadObject returns a copy of the stored
// output so callers never read a struct a test may concurrently mutate.
type mockGlacierClient struct {
	mu       sync.Mutex
	heads    map[string]*s3.HeadObjectOutput
	headErr  error
	restored map[string]bool
}

// setRestore updates the Restore header for a key under the lock. Tests use this
// to transition an object to accessible while WaitForRestore is polling.
func (m *mockGlacierClient) setRestore(key, restore string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if out, ok := m.heads[key]; ok {
		out.Restore = aws.String(restore)
	}
}

func (m *mockGlacierClient) HeadObject(_ context.Context, input *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.headErr != nil {
		return nil, m.headErr
	}
	out, ok := m.heads[*input.Key]
	if !ok {
		return &s3.HeadObjectOutput{}, nil
	}
	// Return a copy so the caller can't race with a concurrent mutation of the
	// stored output.
	cp := *out
	return &cp, nil
}

func (m *mockGlacierClient) RestoreObject(_ context.Context, input *s3.RestoreObjectInput, _ ...func(*s3.Options)) (*s3.RestoreObjectOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.restored == nil {
		m.restored = make(map[string]bool)
	}
	m.restored[*input.Key] = true
	// Simulate the object transitioning to in-progress on next HeadObject.
	if out, ok := m.heads[*input.Key]; ok {
		out.Restore = aws.String(`ongoing-request="true"`)
	}
	return &s3.RestoreObjectOutput{}, nil
}

func TestCheckAndRestore_Accessible(t *testing.T) {
	client := &mockGlacierClient{
		heads: map[string]*s3.HeadObjectOutput{
			"chunk-0.tar.zst": {
				StorageClass:  s3types.StorageClassStandard,
				ContentLength: aws.Int64(1024 * 1024 * 100), // 100 MB
			},
		},
	}
	gr := NewGlacierRestorer(client, 0)
	report, err := gr.CheckAndRestore(context.Background(), "my-bucket", []string{"chunk-0.tar.zst"}, RestoreTierStandard)
	require.NoError(t, err)
	assert.True(t, report.AllAccessible())
	assert.Len(t, report.Accessible, 1)
	assert.Empty(t, report.Frozen)
	assert.Empty(t, report.JustRequested)
	assert.Equal(t, float64(0), report.EstimatedCostUSD)
}

func TestCheckAndRestore_FrozenGlacier(t *testing.T) {
	sizeBytes := int64(1024 * 1024 * 1024) // 1 GB
	client := &mockGlacierClient{
		heads: map[string]*s3.HeadObjectOutput{
			"chunk-1.tar.zst": {
				StorageClass:  s3types.StorageClassGlacier,
				ContentLength: aws.Int64(sizeBytes),
				Restore:       nil, // not yet requested
			},
		},
	}
	gr := NewGlacierRestorer(client, 7)
	report, err := gr.CheckAndRestore(context.Background(), "my-bucket", []string{"chunk-1.tar.zst"}, RestoreTierStandard)
	require.NoError(t, err)
	assert.False(t, report.AllAccessible())
	assert.Len(t, report.Frozen, 1)
	assert.Len(t, report.JustRequested, 1)
	assert.True(t, client.restored["chunk-1.tar.zst"])
	// 1 GB at Standard Glacier: $0.010/GB
	assert.InDelta(t, 0.010, report.EstimatedCostUSD, 0.001)
}

func TestCheckAndRestore_InProgress(t *testing.T) {
	client := &mockGlacierClient{
		heads: map[string]*s3.HeadObjectOutput{
			"chunk-2.tar.zst": {
				StorageClass:  s3types.StorageClassGlacier,
				ContentLength: aws.Int64(512 * 1024 * 1024),
				Restore:       aws.String(`ongoing-request="true"`),
			},
		},
	}
	gr := NewGlacierRestorer(client, 0)
	report, err := gr.CheckAndRestore(context.Background(), "my-bucket", []string{"chunk-2.tar.zst"}, RestoreTierStandard)
	require.NoError(t, err)
	assert.False(t, report.AllAccessible())
	assert.Len(t, report.InProgress, 1)
	assert.Empty(t, report.JustRequested)
	assert.False(t, client.restored["chunk-2.tar.zst"]) // no new request
}

func TestCheckAndRestore_DeepArchive(t *testing.T) {
	sizeBytes := int64(2 * 1024 * 1024 * 1024) // 2 GB
	client := &mockGlacierClient{
		heads: map[string]*s3.HeadObjectOutput{
			"chunk-3.tar.zst": {
				StorageClass:  s3types.StorageClassDeepArchive,
				ContentLength: aws.Int64(sizeBytes),
			},
		},
	}
	gr := NewGlacierRestorer(client, 0)
	report, err := gr.CheckAndRestore(context.Background(), "my-bucket", []string{"chunk-3.tar.zst"}, RestoreTierBulk)
	require.NoError(t, err)
	assert.Len(t, report.JustRequested, 1)
	// 2 GB at Bulk Deep Archive: $0.0025/GB = $0.005
	assert.InDelta(t, 0.005, report.EstimatedCostUSD, 0.001)
}

func TestCheckAndRestore_RestoredCopy(t *testing.T) {
	// Object was restored and the temporary copy is still available.
	expiry := time.Now().Add(48 * time.Hour)
	client := &mockGlacierClient{
		heads: map[string]*s3.HeadObjectOutput{
			"chunk-4.tar.zst": {
				StorageClass: s3types.StorageClassGlacier,
				Restore:      aws.String(`ongoing-request="false", expiry-date="` + expiry.UTC().Format(time.RFC1123) + `"`),
			},
		},
	}
	gr := NewGlacierRestorer(client, 0)
	report, err := gr.CheckAndRestore(context.Background(), "my-bucket", []string{"chunk-4.tar.zst"}, RestoreTierStandard)
	require.NoError(t, err)
	assert.True(t, report.AllAccessible())
	assert.Len(t, report.Accessible, 1)
	obj := report.Objects[0]
	require.NotNil(t, obj.ExpiresAt)
}

func TestCheckAndRestore_MixedStorageClasses(t *testing.T) {
	client := &mockGlacierClient{
		heads: map[string]*s3.HeadObjectOutput{
			"hot.tar.zst": {
				StorageClass:  s3types.StorageClassStandard,
				ContentLength: aws.Int64(100 * 1024 * 1024),
			},
			"cold.tar.zst": {
				StorageClass:  s3types.StorageClassGlacier,
				ContentLength: aws.Int64(100 * 1024 * 1024),
			},
		},
	}
	gr := NewGlacierRestorer(client, 0)
	report, err := gr.CheckAndRestore(context.Background(), "bucket", []string{"hot.tar.zst", "cold.tar.zst"}, RestoreTierExpedited)
	require.NoError(t, err)
	assert.Len(t, report.Accessible, 1)
	assert.Len(t, report.Frozen, 1)
	assert.Len(t, report.JustRequested, 1)
}

func TestWaitForRestore(t *testing.T) {
	callCount := 0
	// First poll: still in-progress; second poll: accessible.
	client := &mockGlacierClient{
		heads: map[string]*s3.HeadObjectOutput{
			"key": {
				StorageClass: s3types.StorageClassGlacier,
				Restore:      aws.String(`ongoing-request="true"`),
			},
		},
	}
	gr := NewGlacierRestorer(client, 0)

	// Transition to accessible after first poll.
	go func() {
		time.Sleep(15 * time.Millisecond)
		client.setRestore("key", `ongoing-request="false"`)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	err := gr.WaitForRestore(ctx, "bucket", []string{"key"}, 10*time.Millisecond, func(pending int) {
		callCount++
	})
	require.NoError(t, err)
	assert.Positive(t, callCount)
}

func TestParseRestoreExpiry(t *testing.T) {
	header := `ongoing-request="false", expiry-date="Fri, 21 Dec 2012 00:00:00 GMT"`
	got := parseRestoreExpiry(header)
	require.NotNil(t, got, "should parse expiry")
	assert.Equal(t, 2012, got.Year())
	assert.Equal(t, time.December, got.Month())
	assert.Equal(t, 21, got.Day())
}

func TestEstimateRetrievalCost(t *testing.T) {
	tests := []struct {
		sizeGB       float64
		storageClass string
		tier         RestoreTier
		wantCost     float64
	}{
		{1.0, string(s3types.StorageClassGlacier), RestoreTierExpedited, 0.030},
		{1.0, string(s3types.StorageClassGlacier), RestoreTierStandard, 0.010},
		{1.0, string(s3types.StorageClassGlacier), RestoreTierBulk, 0.0}, // free: AmazonGlacier Bulk-Retrieval-Bytes (#1391)
		{1.0, string(s3types.StorageClassDeepArchive), RestoreTierBulk, 0.0025},
		{1.0, "STANDARD", RestoreTierStandard, 0.0}, // no retrieval fee
	}

	for _, tt := range tests {
		got := EstimateRetrievalCost(tt.sizeGB, tt.storageClass, tt.tier)
		assert.InDelta(t, tt.wantCost, got, 0.0001, "%s %s", tt.storageClass, tt.tier)
	}
}

func TestIsGlacierClass(t *testing.T) {
	assert.True(t, isGlacierClass(string(s3types.StorageClassGlacier)))
	assert.True(t, isGlacierClass(string(s3types.StorageClassDeepArchive)))
	assert.False(t, isGlacierClass(string(s3types.StorageClassStandard)))
	assert.False(t, isGlacierClass(string(s3types.StorageClassStandardIa)))
	assert.False(t, isGlacierClass(""))
}

func TestFormatAccessibilityReport(t *testing.T) {
	report := &AccessibilityReport{
		JustRequested:    []string{"chunk-0.tar.zst"},
		EstimatedCostUSD: 0.05,
		TotalSizeGB:      5.0,
		Objects: []GlacierObjectInfo{
			{StorageClass: string(s3types.StorageClassGlacier)},
		},
	}
	out := FormatAccessibilityReport(report, RestoreTierStandard)
	assert.Contains(t, out, "Restore requested")
	assert.Contains(t, out, "3–5 hours")
	assert.Contains(t, out, "$0.0500")
}

// TestCheck_IsReadOnly pins #973: the estimate a dry run or cost cap looks at
// must come from a check that requests nothing.
func TestCheck_IsReadOnly(t *testing.T) {
	gib := aws.Int64(1024 * 1024 * 1024)
	client := &mockGlacierClient{
		heads: map[string]*s3.HeadObjectOutput{
			"cold.tar.zst": {StorageClass: s3types.StorageClassGlacier, ContentLength: gib},
			"deep.tar.zst": {StorageClass: s3types.StorageClassDeepArchive, ContentLength: gib},
			"hot.tar.zst":  {StorageClass: s3types.StorageClassStandard},
		},
	}
	gr := NewGlacierRestorer(client, 0)
	report, err := gr.Check(context.Background(), "b", []string{"cold.tar.zst", "deep.tar.zst", "hot.tar.zst"}, RestoreTierStandard)
	require.NoError(t, err)
	assert.Empty(t, client.restored, "Check must not issue RestoreObject")
	assert.ElementsMatch(t, []string{"cold.tar.zst", "deep.tar.zst"}, report.Frozen)
	assert.Empty(t, report.JustRequested)
	// 1 GB GLACIER + 1 GB DEEP_ARCHIVE, standard tier, and a restore request
	// each: $0.05 and $0.10 per 1,000 (#1442).
	assert.InDelta(t, 0.030+0.00015, report.EstimatedCostUSD, 1e-9)
	assert.False(t, report.AllAccessible())
	assert.Contains(t, FormatAccessibilityReport(report, RestoreTierStandard),
		"2 chunk(s) are archived and need a retrieval request (none sent)")
}

// TestRequestRestore_RequestsFrozenOnce: the request phase sends one
// RestoreObject per frozen key, skips in-progress ones, and a second call
// doesn't repeat them.
func TestRequestRestore_RequestsFrozenOnce(t *testing.T) {
	client := &countingGlacierClient{mockGlacierClient: mockGlacierClient{heads: map[string]*s3.HeadObjectOutput{
		"cold.tar.zst":     {StorageClass: s3types.StorageClassGlacier},
		"inflight.tar.zst": {StorageClass: s3types.StorageClassGlacier, Restore: aws.String(`ongoing-request="true"`)},
	}}}
	gr := NewGlacierRestorer(client, 0)
	ctx := context.Background()
	report, err := gr.Check(ctx, "b", []string{"cold.tar.zst", "inflight.tar.zst"}, RestoreTierBulk)
	require.NoError(t, err)
	require.Equal(t, 0, client.calls)

	require.NoError(t, gr.RequestRestore(ctx, "b", report, RestoreTierBulk))
	require.NoError(t, gr.RequestRestore(ctx, "b", report, RestoreTierBulk))
	assert.Equal(t, 1, client.calls, "only the frozen key is requested, and only once")
	assert.Equal(t, []string{"cold.tar.zst"}, report.JustRequested)
	assert.Equal(t, []string{"inflight.tar.zst"}, report.InProgress)
}

// TestRequestRestore_Error names the failing key and records nothing as sent.
func TestRequestRestore_Error(t *testing.T) {
	client := &failingRestoreClient{mockGlacierClient: mockGlacierClient{heads: map[string]*s3.HeadObjectOutput{
		"cold.tar.zst": {StorageClass: s3types.StorageClassGlacier},
	}}}
	gr := NewGlacierRestorer(client, 0)
	ctx := context.Background()
	report, err := gr.Check(ctx, "b", []string{"cold.tar.zst"}, "")
	require.NoError(t, err)
	err = gr.RequestRestore(ctx, "b", report, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cold.tar.zst")
	assert.Empty(t, report.JustRequested)

	_, err = gr.CheckAndRestore(ctx, "b", []string{"cold.tar.zst"}, "")
	require.Error(t, err)
}

// countingGlacierClient counts RestoreObject calls.
type countingGlacierClient struct {
	mockGlacierClient
	calls int
}

func (c *countingGlacierClient) RestoreObject(ctx context.Context, in *s3.RestoreObjectInput, opts ...func(*s3.Options)) (*s3.RestoreObjectOutput, error) {
	c.calls++
	return c.mockGlacierClient.RestoreObject(ctx, in, opts...)
}

// failingRestoreClient fails every RestoreObject.
type failingRestoreClient struct{ mockGlacierClient }

func (c *failingRestoreClient) RestoreObject(context.Context, *s3.RestoreObjectInput, ...func(*s3.Options)) (*s3.RestoreObjectOutput, error) {
	return nil, assert.AnError
}
