//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// runSplit runs the binary and returns its stdout and stderr separately, plus
// the error (nil on success), so a test can hold stdout to a contract that
// CombinedOutput would blur.
func runSplit(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, cargoshipBin, args...)
	cmd.Env = os.Environ()
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err = cmd.Run()
	return out.String(), errb.String(), err
}

// datasetIDFromList returns the single dataset ID `dataset list --json` reports.
func datasetIDFromList(t *testing.T, url string) string {
	t.Helper()
	out, stderr, err := runSplit(t, "dataset", "list", url, "--region", "us-east-1", "--json")
	if err != nil {
		t.Fatalf("dataset list: %v\nstdout:\n%s\nstderr:\n%s", err, out, stderr)
	}
	var rows []struct {
		DatasetID string `json:"dataset_id"`
	}
	if err := json.Unmarshal([]byte(out), &rows); err != nil || len(rows) != 1 || rows[0].DatasetID == "" {
		t.Fatalf("dataset list --json: want one dataset, got err=%v\n%s", err, out)
	}
	return rows[0].DatasetID
}

// TestJSONOutput_StdoutIsOnlyJSON pins #894: with --json (or --format json),
// stdout must hold the JSON document and nothing else. Log lines, warnings and
// progress go to stderr. Before the fix the logger wrote to stdout, so a log
// line (the pricing-fallback WARN, a context notice) came before the JSON and
// broke every parser that read the whole of stdout.
func TestJSONOutput_StdoutIsOnlyJSON(t *testing.T) {
	const bucket = "json-stdout-e2e"
	t.Setenv("CARGOSHIP_BUDGET_STORE", filepath.Join(t.TempDir(), "budgets.json"))

	url := uploadTree(t, bucket, map[string]string{
		"dvc.yaml":   "stages:\n  prepare:\n    cmd: echo prepare\n    outs:\n      - data\n",
		"data/a.txt": "cargoship-test json stdout a\n",
		"data/b.txt": "cargoship-test json stdout b\n",
	})
	_, uploadID := splitUploadURL(t, url)

	// A dataset with two versions, for dataset list/versions/diff.
	syncSrc := t.TempDir()
	writeFile(t, filepath.Join(syncSrc, "one.txt"), "cargoship-test sync one\n")
	syncURL := "s3://" + bucket + "/ds"
	runCargoship(t, "sync", syncSrc, syncURL, "--region", "us-east-1")
	writeFile(t, filepath.Join(syncSrc, "two.txt"), "cargoship-test sync two\n")
	runCargoship(t, "sync", syncSrc, syncURL, "--region", "us-east-1")
	datasetID := datasetIDFromList(t, syncURL)

	// A fleet writer, for fleet status/lock-status.
	fleetSrc := t.TempDir()
	writeFile(t, filepath.Join(fleetSrc, "f.txt"), "cargoship-test fleet\n")
	fleetURL := "s3://" + bucket + "/nas"
	runCargoship(t, "ghostship", "run", fleetSrc, fleetURL, "--writer-id", "box-1", "--once", "--region", "us-east-1")

	runCargoship(t, "budget", "set", "json-proj", "--cost", "100", "--volume", "50")

	estSrc := t.TempDir()
	writeFile(t, filepath.Join(estSrc, "e.txt"), "cargoship-test estimate\n")

	cases := []struct {
		name string
		args []string
		// wantErr: the command fails here (no cost records yet). Its stdout
		// must then be empty: the error line belongs on stderr.
		wantErr bool
		// failsWithReport: the command exits 1 on its verdict, but stdout is
		// still the JSON report (fleet lock-status on the emulator's
		// unversioned bucket is CRITICAL, #1308).
		failsWithReport bool
	}{
		{name: "info", args: []string{"info", url, "--region", "us-east-1", "--json"}},
		{name: "estimate", args: []string{"estimate", estSrc, "--format", "json"}},
		{name: "cost estimate", args: []string{"cost", "estimate", "--size", "10GB", "--json"}},
		{name: "cost pricing", args: []string{"cost", "pricing", "--json"}},
		{name: "cost projects", args: []string{"cost", "projects", "--json"}},
		{name: "cost upload", args: []string{"cost", "upload", "--bucket", bucket, "--prefix", "archives", "--upload-id", uploadID, "--region", "us-east-1", "--json"}},
		{name: "cost report", args: []string{"cost", "report", "--period", "month", "--json"}},
		{name: "cost history", args: []string{"cost", "history", "--json"}},
		{name: "cost benchmark-compare", args: []string{"cost", "benchmark-compare", "--tool", "aws-cli", "--size-gb", "1", "--files", "1000", "--json"}},
		{name: "cost summary", args: []string{"cost", "summary", "--by-dvc-stage", "prepare", "--json"}, wantErr: true},
		{name: "cost project", args: []string{"cost", "project", "json-proj", "--json"}, wantErr: true},
		{name: "cost forecast", args: []string{"cost", "forecast", "--json"}, wantErr: true},
		{name: "cost burnrate", args: []string{"cost", "burnrate", "--json"}, wantErr: true},
		{name: "cost exhaustion", args: []string{"cost", "exhaustion", "--budget", "100", "--json"}, wantErr: true},
		{name: "budget status", args: []string{"budget", "status", "json-proj", "--json"}},
		{name: "budget status --global", args: []string{"budget", "status", "--global", "--json"}},
		{name: "budget list", args: []string{"budget", "list", "--json"}},
		{name: "dataset list", args: []string{"dataset", "list", syncURL, "--region", "us-east-1", "--json"}},
		{name: "dataset versions", args: []string{"dataset", "versions", syncURL, "--dataset-id", datasetID, "--region", "us-east-1", "--json"}},
		{name: "dataset diff", args: []string{"dataset", "diff", syncURL, "--dataset-id", datasetID, "--from", "1", "--to", "2", "--region", "us-east-1", "--json"}},
		{name: "fleet status", args: []string{"fleet", "status", fleetURL, "--region", "us-east-1", "--json"}},
		{name: "fleet lock-status", args: []string{"fleet", "lock-status", fleetURL, "--region", "us-east-1", "--json"}, failsWithReport: true},
		{name: "dvc stages", args: []string{"dvc", "stages", url, "--region", "us-east-1", "--json"}},
		{name: "dvc status", args: []string{"dvc", "status", t.TempDir(), url, "--region", "us-east-1", "--json"}},
		{name: "restore", args: []string{"restore", url, t.TempDir(), "--all", "--region", "us-east-1", "--json"}},
		{name: "restore --dry-run", args: []string{"restore", url, t.TempDir(), "--all", "--dry-run", "--region", "us-east-1", "--json"}},
		{name: "access-check", args: []string{"access-check", "s3://" + bucket + "/archives", "--region", "us-east-1", "--format", "json"}},
		{name: "lifecycle tag-existing", args: []string{"lifecycle", "tag-existing", "s3://" + bucket + "/archives", "--dry-run", "--region", "us-east-1", "--json"}},
		{name: "balance", args: []string{"balance", url, "--region", "us-east-1", "--format", "json"}},
		{name: "analyze", args: []string{"analyze", "s3://" + bucket + "/archives", "--region", "us-east-1", "--format", "json", "--progress=false"}},
		{name: "alerts config", args: []string{"alerts", "config", "--json"}},
		{name: "config --show", args: []string{"config", "--show", "--format", "json"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, err := runSplit(t, tc.args...)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("cargoship %v succeeded; this case expects the no-records error\nstdout:\n%s", tc.args, stdout)
				}
				if stdout != "" {
					t.Fatalf("cargoship %v failed with output on stdout; it belongs on stderr\nstdout:\n%s\nstderr:\n%s", tc.args, stdout, stderr)
				}
				return
			}
			if tc.failsWithReport {
				var exitErr *exec.ExitError
				if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
					t.Fatalf("cargoship %v: want exit 1 on its verdict, got %v\nstdout:\n%s\nstderr:\n%s", tc.args, err, stdout, stderr)
				}
			} else if err != nil {
				t.Fatalf("cargoship %v: %v\nstdout:\n%s\nstderr:\n%s", tc.args, err, stdout, stderr)
			}
			var v any
			if err := json.Unmarshal([]byte(stdout), &v); err != nil {
				t.Fatalf("cargoship %v: stdout is not one JSON document (%v)\nstdout:\n%s\nstderr:\n%s", tc.args, err, stdout, stderr)
			}
		})
	}
}

// TestErrorLine_GoesToStderr pins #894: the top-level error line went to
// stdout, so `2>/dev/null` didn't hide it and it landed in captured output.
func TestErrorLine_GoesToStderr(t *testing.T) {
	stdout, stderr, err := runSplit(t, "info", "s3://json-stdout-missing-bucket/x/uploads/20260101-deadbeef", "--region", "us-east-1", "--json")
	if err == nil {
		t.Fatalf("info on a missing bucket succeeded:\n%s", stdout)
	}
	if strings.Contains(stdout, "error executing command") {
		t.Errorf("the error line went to stdout:\n%s", stdout)
	}
	if !strings.Contains(stderr, "error executing command") {
		t.Errorf("the error line is missing from stderr:\nstderr:\n%s\nstdout:\n%s", stderr, stdout)
	}
}

// TestCompletion_StdoutIsOnlyCompletions pins the reason main.go gave for
// stdout: shells read completions from stdout, so they must stay there, and
// nothing else may join them. Before #894 the first run in a new HOME logged
// "First run detected, creating default context" to stdout, and the shell
// offered that log line as a completion.
func TestCompletion_StdoutIsOnlyCompletions(t *testing.T) {
	home := t.TempDir() // a first run: no context file yet
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))

	stdout, stderr, err := runSplit(t, "__complete", "upload", "--storage-cl")
	if err != nil {
		t.Fatalf("__complete: %v\nstderr:\n%s", err, stderr)
	}
	want := "--storage-class\t"
	lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], want) || !strings.HasPrefix(lines[1], ":") {
		t.Errorf("__complete stdout = %q, want one %q completion and the :directive line\nstderr:\n%s", stdout, want, stderr)
	}

	script, stderr, err := runSplit(t, "completion", "bash")
	if err != nil {
		t.Fatalf("completion bash: %v\nstderr:\n%s", err, stderr)
	}
	if !strings.HasPrefix(script, "# bash completion") {
		t.Errorf("completion bash stdout does not start with the script:\n%.300s", script)
	}
}
