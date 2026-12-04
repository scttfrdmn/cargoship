package cmd

import (
	"strings"
	"testing"
)

// TestGhostshipRun_SingleSourceRequiresWriterID pins #1448: `ghostship run
// SOURCE_DIR S3_URL` with no writer id wrote its data to P/uploads/ and its
// heartbeat to P/status.json, outside writers/<id>/, where fleet status and
// fleet monitor never look, so a dead agent of this kind was never alerted
// on, and it had no per-writer budget. It is now a usage error, before any
// AWS call.
func TestGhostshipRun_SingleSourceRequiresWriterID(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1") // a run that got past the check must not reach AWS
	t.Setenv("CARGOSHIP_WRITER_ID", "")
	dir := t.TempDir()

	out, err := runGhostship(t, "run", dir, "s3://b/p", "--once", "--ignore-budget")
	if err == nil {
		t.Fatalf("run SOURCE_DIR S3_URL without a writer id was accepted:\n%s", out)
	}
	if code := ExitCode(err); code != ExitUsage {
		t.Errorf("exit code %d, want %d (usage): %v", code, ExitUsage, err)
	}
	for _, want := range []string{"--writer-id", "CARGOSHIP_WRITER_ID", "fleet status"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not name %q: %v", want, err)
		}
	}

	// The environment variable is a writer id too: the run gets past the
	// check, and fails later, reaching for the unreachable endpoint.
	t.Setenv("CARGOSHIP_WRITER_ID", "box-1")
	_, err = runGhostship(t, "run", dir, "s3://b/p", "--once", "--ignore-budget")
	if err != nil && ExitCode(err) == ExitUsage {
		t.Errorf("CARGOSHIP_WRITER_ID did not count as a writer id: %v", err)
	}
}
