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
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

// runStdoutStderr runs the binary and returns its stdout and stderr apart, and
// the error (nil on success).
func runStdoutStderr(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, cargoshipBin, args...)
	cmd.Env = os.Environ()
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err = cmd.Run()
	return out.String(), errb.String(), err
}

// uploadJSON is the result object `upload --json` and `sync --json` print.
type uploadJSON struct {
	UploadID     string `json:"upload_id"`
	Bucket       string `json:"bucket"`
	Prefix       string `json:"prefix"`
	ManifestKey  string `json:"manifest_key"`
	Files        int64  `json:"files"`
	Bytes        int64  `json:"bytes"`
	Chunks       int    `json:"chunks"`
	Direct       bool   `json:"direct"`
	StorageClass string `json:"storage_class"`
	Skipped      struct {
		Symlinks int64 `json:"symlinks"`
		Special  int64 `json:"special"`
	} `json:"skipped"`
	DatasetID        string `json:"dataset_id"`
	Version          int    `json:"version"`
	PreviousUploadID string `json:"previous_upload_id"`
	Unchanged        bool   `json:"unchanged"`

	Error    string `json:"error"`
	ExitCode int    `json:"exit_code"`
}

// runJSON runs a --json command and decodes the whole of its stdout, which
// must be one JSON object.
func runJSON(t *testing.T, wantOK bool, args ...string) uploadJSON {
	t.Helper()
	stdout, stderr, err := runStdoutStderr(t, args...)
	if (err == nil) != wantOK {
		t.Fatalf("cargoship %v: err=%v, want success=%v\nstdout:\n%s\nstderr:\n%s", args, err, wantOK, stdout, stderr)
	}
	var r uploadJSON
	if derr := json.Unmarshal([]byte(stdout), &r); derr != nil {
		t.Fatalf("cargoship %v: stdout is not one JSON object (%v)\nstdout:\n%s\nstderr:\n%s", args, derr, stdout, stderr)
	}
	return r
}

// TestUploadJSON_ResultOnStdout pins #1279: `upload --json` prints one result
// object on stdout, and its progress (the "Manifest uploaded" line scripts
// used to scrape) goes to stderr.
func TestUploadJSON_ResultOnStdout(t *testing.T) {
	const bucket = "upload-json-e2e"
	if err := createBucket(substrateURL, bucket); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "a.txt"), "cargoship-test upload json a\n")
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writeFile(t, filepath.Join(src, "sub", "b.txt"), "cargoship-test upload json b\n")
	wantSymlinks := int64(0)
	if runtime.GOOS != "windows" {
		if err := os.Symlink("a.txt", filepath.Join(src, "link")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		wantSymlinks = 1
	}

	t.Run("direct", func(t *testing.T) {
		stdout, stderr, err := runStdoutStderr(t, "upload", src, "s3://"+bucket+"/direct", "--region", "us-east-1", "--json")
		if err != nil {
			t.Fatalf("upload --json: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		var r uploadJSON
		if derr := json.Unmarshal([]byte(stdout), &r); derr != nil {
			t.Fatalf("stdout is not one JSON object (%v)\nstdout:\n%s\nstderr:\n%s", derr, stdout, stderr)
		}
		if !strings.Contains(stderr, "Manifest uploaded") {
			t.Errorf("the progress lines are not on stderr:\n%s", stderr)
		}
		if r.UploadID == "" || r.Bucket != bucket || r.Prefix != "direct" {
			t.Errorf("upload_id/bucket/prefix = %q/%q/%q", r.UploadID, r.Bucket, r.Prefix)
		}
		if want := "direct/uploads/" + r.UploadID + "/manifest.json.gz"; r.ManifestKey != want {
			t.Errorf("manifest_key = %q, want %q", r.ManifestKey, want)
		}
		headObject(t, bucket, r.ManifestKey)
		if r.Files != 2 || r.Bytes == 0 || !r.Direct || r.Chunks != 0 || r.StorageClass != "STANDARD" {
			t.Errorf("files=%d bytes=%d direct=%v chunks=%d storage_class=%q, want 2 files in direct mode, STANDARD",
				r.Files, r.Bytes, r.Direct, r.Chunks, r.StorageClass)
		}
		if r.Skipped.Symlinks != wantSymlinks || r.Skipped.Special != 0 {
			t.Errorf("skipped = %+v, want %d symlink(s)", r.Skipped, wantSymlinks)
		}
	})

	t.Run("deprecated flag", func(t *testing.T) {
		// #1341: cobra printed "Flag --interactive has been deprecated" on stdout,
		// ahead of the JSON object, so a script's parse of stdout failed.
		stdout, stderr, err := runStdoutStderr(t, "upload", src, "s3://"+bucket+"/deprecated", "--region", "us-east-1",
			"--json", "--interactive")
		if err != nil {
			t.Fatalf("upload --json --interactive: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		var r uploadJSON
		if derr := json.Unmarshal([]byte(stdout), &r); derr != nil {
			t.Fatalf("stdout is not one JSON object (%v)\nstdout:\n%s\nstderr:\n%s", derr, stdout, stderr)
		}
		if r.UploadID == "" || r.Files != 2 {
			t.Errorf("upload_id=%q files=%d, want an upload of 2 files", r.UploadID, r.Files)
		}
		if !strings.Contains(stderr, "Flag --interactive has been deprecated") {
			t.Errorf("the deprecation notice is not on stderr:\n%s", stderr)
		}
	})

	t.Run("quiet", func(t *testing.T) {
		// #1300: --quiet drops the "Manifest uploaded" line too; the JSON
		// result on stdout is what names the upload.
		stdout, stderr, err := runStdoutStderr(t, "upload", src, "s3://"+bucket+"/quiet", "--region", "us-east-1", "--json", "--quiet")
		if err != nil {
			t.Fatalf("upload --json --quiet: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		var r uploadJSON
		if derr := json.Unmarshal([]byte(stdout), &r); derr != nil {
			t.Fatalf("stdout is not one JSON object (%v)\nstdout:\n%s\nstderr:\n%s", derr, stdout, stderr)
		}
		if strings.Contains(stderr, "Manifest uploaded") {
			t.Errorf("--quiet printed the manifest line:\n%s", stderr)
		}
		if want := "quiet/uploads/" + r.UploadID + "/manifest.json.gz"; r.UploadID == "" || r.ManifestKey != want || r.Files != 2 {
			t.Errorf("upload_id=%q manifest_key=%q files=%d, want an upload of 2 files with manifest %q", r.UploadID, r.ManifestKey, r.Files, want)
		}
		headObject(t, bucket, r.ManifestKey)
	})

	t.Run("chunked", func(t *testing.T) {
		r := runJSON(t, true, "upload", src, "s3://"+bucket+"/chunked", "--region", "us-east-1", "--direct-upload=false", "--json")
		if r.Direct || r.Chunks < 1 || r.Files != 2 {
			t.Errorf("direct=%v chunks=%d files=%d, want a chunked upload of 2 files", r.Direct, r.Chunks, r.Files)
		}
		headObject(t, bucket, r.ManifestKey)
	})

	t.Run("failure", func(t *testing.T) {
		stdout, stderr, err := runStdoutStderr(t, "upload", src, "s3://upload-json-missing-bucket/p", "--region", "us-east-1", "--json")
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			t.Fatalf("upload to a missing bucket: err=%v, want exit 1\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		var r uploadJSON
		if derr := json.Unmarshal([]byte(stdout), &r); derr != nil {
			t.Fatalf("a failed upload's stdout is not one JSON object (%v)\nstdout:\n%s\nstderr:\n%s", derr, stdout, stderr)
		}
		if r.Error == "" || r.ExitCode != 1 {
			t.Errorf("error object = %+v, want an error and exit_code 1", r)
		}
	})
}

// TestSyncJSON_DatasetVersions pins #1279 for sync: the result carries the
// dataset and version it wrote, and a sync with nothing to do says so.
func TestSyncJSON_DatasetVersions(t *testing.T) {
	const bucket = "sync-json-e2e"
	if err := createBucket(substrateURL, bucket); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "one.txt"), "cargoship-test sync json one\n")
	dest := "s3://" + bucket + "/ds"

	v1 := runJSON(t, true, "sync", src, dest, "--region", "us-east-1", "--json")
	if v1.UploadID == "" || v1.DatasetID != v1.UploadID || v1.Version != 1 || v1.Files != 1 {
		t.Fatalf("first sync = %+v, want a new dataset (its own upload id), v1, 1 file", v1)
	}
	headObject(t, bucket, v1.ManifestKey)

	writeFile(t, filepath.Join(src, "two.txt"), "cargoship-test sync json two\n")
	v2 := runJSON(t, true, "sync", src, dest, "--region", "us-east-1", "--json")
	if v2.UploadID == "" || v2.UploadID == v1.UploadID || v2.DatasetID != v1.DatasetID || v2.Version != 2 ||
		v2.PreviousUploadID != v1.UploadID || v2.Files != 1 {
		t.Fatalf("second sync = %+v, want v2 of dataset %s after %s, with the 1 changed file", v2, v1.DatasetID, v1.UploadID)
	}

	same := runJSON(t, true, "sync", src, dest, "--region", "us-east-1", "--json")
	if !same.Unchanged || same.UploadID != "" || same.DatasetID != v1.DatasetID || same.Version != 2 {
		t.Fatalf("unchanged sync = %+v, want unchanged, no upload, dataset %s still at v2", same, v1.DatasetID)
	}
}

// infoLine matches a log line at INFO level, as the CLI's charmbracelet
// handler renders it ("3:04PM INFO cargoship 🚢 : created …").
var infoLine = regexp.MustCompile(`(?m)^.*\bINFO\b.*$`)

// TestUploadQuiet_NoInfoLogs pins #1382: `upload --quiet` still wrote one INFO
// log line on stderr, "created basic S3 transporter", from the transporter
// factory. --quiet drops the informational lines (#1254, #1300), and that one
// is a construction detail, so it logs at debug level now and --verbose shows
// it.
func TestUploadQuiet_NoInfoLogs(t *testing.T) {
	const bucket = "upload-quiet-e2e"
	if err := createBucket(substrateURL, bucket); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "a.txt"), "cargoship-test upload quiet a\n")
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writeFile(t, filepath.Join(src, "sub", "b.txt"), "cargoship-test upload quiet b\n")

	for _, tc := range []struct {
		name string
		cmd  string
		args []string
	}{
		{"direct", "upload", nil},
		{"chunked", "upload", []string{"--direct-upload=false"}},
		{"json", "upload", []string{"--json"}},
		{"sync", "sync", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{tc.cmd, src, "s3://" + bucket + "/" + tc.name, "--region", "us-east-1", "--quiet"}, tc.args...)
			stdout, stderr, err := runStdoutStderr(t, args...)
			if err != nil {
				t.Fatalf("%s --quiet: %v\nstdout:\n%s\nstderr:\n%s", tc.cmd, err, stdout, stderr)
			}
			if got := infoLine.FindAllString(stderr, -1); len(got) > 0 {
				t.Errorf("--quiet wrote %d INFO line(s) on stderr:\n%s", len(got), strings.Join(got, "\n"))
			}
		})
	}

	t.Run("verbose shows it", func(t *testing.T) {
		_, stderr, err := runStdoutStderr(t, "upload", src, "s3://"+bucket+"/verbose", "--region", "us-east-1", "--quiet", "--verbose")
		if err != nil {
			t.Fatalf("upload --quiet --verbose: %v\nstderr:\n%s", err, stderr)
		}
		if !strings.Contains(stderr, "created basic S3 transporter") {
			t.Errorf("--verbose did not log the transporter at debug level:\nstderr:\n%s", stderr)
		}
	})
}
