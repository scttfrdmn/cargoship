//go:build integration

package s3

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/observability/tracing"
)

// TestTransporter_ATracedStreamedUploadSaysTheBytesItSent pins #2611 for the
// tracing figures. A streamed body, a pipeline chunk's, comes with no size,
// and the span said what archive.Size said: 0, or the chunk's bytes before
// compression. Its file.size, s3.bytes_transferred and throughput are of the
// bytes the body sent.
func TestTransporter_ATracedStreamedUploadSaysTheBytesItSent(t *testing.T) {
	exporter := inMemorySpans(t)

	bucket := testBucket
	if useRealAWS {
		bucket = realAWSBucket
	}
	tr := NewTransporter(getTestS3Client(), awsconfig.S3Config{Bucket: bucket, MultipartChunkSize: 5 << 20, Concurrency: 2})
	tr.SetTracer(tracing.NewS3Tracer())
	const part = "cargoship-test 2611 streamed body\n"
	body := io.MultiReader(strings.NewReader(strings.Repeat(part, 1000)), strings.NewReader(part))
	want := int64(len(part) * 1001)
	key := fmt.Sprintf("transporter-sent-2611/%d", time.Now().UnixNano())

	res, err := tr.Upload(context.Background(), Archive{Key: key, Reader: body})
	require.NoError(t, err)
	assertSaysItSent(t, exporter, res, want)
}

// TestTransporter_AnUploadWithARetriedPartSaysTheBytesItStored pins the
// review of #2611: an upload whose part S3 answered with a 500, and the SDK
// sent again, says the bytes the object holds, not those and the part's
// again. The transfer manager (v0.6.2) sends each part from a buffer of its
// own, so the retry doesn't read the body again, and this passes on the
// counter before the review too; it would catch a transfer manager that
// sought back and read a part of the body again, which the counter now
// counts once, and Upload takes the stored size from the transfer
// manager's result where it gives one.
func TestTransporter_AnUploadWithARetriedPartSaysTheBytesItStored(t *testing.T) {
	if useRealAWS {
		t.Skip("injects a 500 into the emulator's responses")
	}
	exporter := inMemorySpans(t)
	failing := &failFirst{match: func(r *http.Request) bool {
		return r.Method == http.MethodPut && r.URL.Query().Get("partNumber") == "1"
	}}
	client := s3.New(getTestS3Client().Options(), func(o *s3.Options) {
		failing.next = o.HTTPClient
		if failing.next == nil {
			failing.next = awshttp.NewBuildableClient()
		}
		o.HTTPClient = failing
	})
	tr := NewTransporter(client, awsconfig.S3Config{Bucket: testBucket, MultipartChunkSize: 5 << 20,
		MultipartThreshold: 5 << 20, Concurrency: 2})
	tr.SetTracer(tracing.NewS3Tracer())
	const want = 5<<20 + 2611
	key := fmt.Sprintf("transporter-sent-2611-retry/%d", time.Now().UnixNano())

	// A body that can seek, as a file can, which a transfer manager could
	// seek back in to send a part again.
	res, err := tr.Upload(context.Background(), Archive{Key: key, Reader: strings.NewReader(strings.Repeat("c", want))})
	require.NoError(t, err)
	require.True(t, failing.failed.Load(), "S3 answered part 1 with a 500 once")
	assert.NotEmpty(t, res.UploadID, "a multipart upload")
	assertSaysItSent(t, exporter, res, want)
}

// failFirst answers the first request match picks with S3's 500, which the
// SDK retries, and sends every other to next.
type failFirst struct {
	next   s3.HTTPClient
	match  func(*http.Request) bool
	failed atomic.Bool
}

func (f *failFirst) Do(r *http.Request) (*http.Response, error) {
	if !f.match(r) || !f.failed.CompareAndSwap(false, true) {
		return f.next.Do(r)
	}
	if r.Body != nil {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
	}
	const body = `<?xml version="1.0" encoding="UTF-8"?>` +
		`<Error><Code>InternalError</Code><Message>cargoship-test 2611 retry</Message></Error>`
	return &http.Response{
		StatusCode: http.StatusInternalServerError, Status: "500 Internal Server Error", Proto: "HTTP/1.1",
		ProtoMajor: 1, ProtoMinor: 1, Header: http.Header{"Content-Type": {"application/xml"}},
		Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Request: r,
	}, nil
}

// inMemorySpans records the spans the test's uploads end, for as long as it
// runs.
func inMemorySpans(t *testing.T) *tracetest.InMemoryExporter {
	t.Helper()
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(context.Background())
	})
	return exporter
}

// assertSaysItSent asserts that the one span exporter holds, and res, the
// upload's result, say the upload sent want bytes.
func assertSaysItSent(t *testing.T, exporter *tracetest.InMemoryExporter, res *UploadResult, want int64) {
	t.Helper()
	spans := exporter.GetSpans()
	require.Len(t, spans, 1)
	attrs := map[attribute.Key]attribute.Value{}
	for _, a := range spans[0].Attributes {
		attrs[a.Key] = a.Value
	}
	assert.Equal(t, want, attrs[tracing.AttrFileSize].AsInt64(), "file.size is the bytes sent")
	assert.Equal(t, want, attrs["s3.bytes_transferred"].AsInt64())
	assert.InEpsilon(t, float64(want), res.Throughput*res.Duration.Seconds()*(1024*1024), 1e-6,
		"the throughput is of the bytes sent")
}
