//go:build integration

package s3

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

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
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(context.Background())
	})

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
