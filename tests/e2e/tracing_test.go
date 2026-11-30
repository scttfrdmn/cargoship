//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestUpload_TracingEmitsPipelineSpans pins #1044: --tracing set up an exporter
// but never turned on PipelineConfig.EnableTracing, so the pipeline produced no
// spans. With the stdout exporter the pipeline's spans (instrumentation scope
// .../pkg/pipeline, span "upload") now appear in the output.
func TestUpload_TracingEmitsPipelineSpans(t *testing.T) {
	const bucket = "upload-tracing"
	if err := createBucket(substrateURL, bucket); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test tracing\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	out := runCargoship(t, "upload", src, "s3://"+bucket+"/traced", "--region", "us-east-1",
		"--quiet", "--tracing", "--tracing-exporter", "stdout")
	if !strings.Contains(out, `"github.com/scttfrdmn/cargoship/pkg/pipeline"`) {
		t.Fatalf("--tracing exported no pipeline spans:\n%s", out)
	}
}
