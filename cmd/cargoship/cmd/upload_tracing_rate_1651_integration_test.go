//go:build integration

package cmd

import (
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

// TestUpload_TracingSampleRateZeroRecordsNoTrace pins #1651: tracing.Config
// reads a sample rate of 0 as its default, 1.0, so `--tracing-sample-rate 0`
// recorded and exported every trace while the upload printed "Sample Rate:
// 0%". The collector is a TCP listener that counts the exporter's
// connections; the 1.0 case shows a trace reaches it.
//
// #1764 review: each case starts on a no-op global tracer provider. The
// upload with tracing sets the global one and shuts it down when it ends, so
// the "0" case ran on the provider the "1.0" case had shut down.
func TestUpload_TracingSampleRateZeroRecordsNoTrace(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1651 tracing\n"})
	for i, tt := range []struct {
		rate     string
		exported bool
	}{{"1.0", true}, {"0", false}} {
		t.Run(tt.rate, func(t *testing.T) {
			prev := otel.GetTracerProvider()
			otel.SetTracerProvider(tracenoop.NewTracerProvider())
			t.Cleanup(func() { otel.SetTracerProvider(prev) })

			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			t.Cleanup(func() { _ = ln.Close() })
			var conns atomic.Int32
			go func() {
				for {
					c, err := ln.Accept()
					if err != nil {
						return
					}
					conns.Add(1)
					_ = c.Close()
				}
			}()

			out, err := runOut(t, NewUploadCmd(), src, fmt.Sprintf("s3://%s/t%d", e.bucket, i), "--region", testRegion,
				"--ignore-budget", "--tracing", "--tracing-exporter", "otlp", "--tracing-endpoint", ln.Addr().String(),
				"--tracing-sample-rate", tt.rate)
			require.NoError(t, err, out)
			exported := func() bool { return conns.Load() > 0 }
			if tt.exported {
				assert.Eventually(t, exported, 5*time.Second, 10*time.Millisecond, "no trace reached the collector")
				return
			}
			assert.Contains(t, out, "Sample Rate:       0%")
			assert.Never(t, exported, 500*time.Millisecond, 10*time.Millisecond, "a trace was exported")
		})
	}
}
