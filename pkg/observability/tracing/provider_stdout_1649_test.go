package tracing

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestNewTracerProvider_StdoutExporterWritesToTheCurrentStdout pins #1649: the
// stdout exporter wrote to the os.Stdout of package init, so `upload --json
// --tracing`, which points os.Stdout at stderr while it runs, still printed
// its spans on the real stdout, ahead of the JSON document. The exporter now
// writes to os.Stdout as it is when the provider is made.
func TestNewTracerProvider_StdoutExporterWritesToTheCurrentStdout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stdout")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	orig := os.Stdout
	os.Stdout = f
	defer func() { os.Stdout = orig }()

	ctx := context.Background()
	tp, err := NewTracerProvider(ctx, Config{Enabled: true, ExporterType: "stdout", ServiceName: "cargoship", ServiceVersion: "test"})
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = orig // the run is over; the exporter keeps the writer it was given
	_, span := tp.Tracer("cargoship-test").Start(ctx, "cargoship-test-span-1649")
	span.End()
	if err := tp.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "cargoship-test-span-1649") {
		t.Fatalf("the span wasn't written to the stdout in place when the provider was made; it got %q", got)
	}
}
