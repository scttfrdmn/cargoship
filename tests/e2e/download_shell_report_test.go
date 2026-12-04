//go:build e2e

// End-to-end regressions for #983's remainder: download --verbose was
// accepted and never read, and the shell's get printed nothing when a file
// failed to restore.
package e2e

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// removeObjectsNamed deletes every object in bucket whose key contains name,
// and returns how many it deleted.
func removeObjectsNamed(t *testing.T, bucket, name string) int {
	t.Helper()
	ctx := context.Background()
	client := fixtureS3Client()
	page, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket)})
	if err != nil {
		t.Fatalf("list %s: %v", bucket, err)
	}
	n := 0
	for _, o := range page.Contents {
		key := aws.ToString(o.Key)
		if !strings.Contains(key, name) {
			continue
		}
		if _, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)}); err != nil {
			t.Fatalf("delete %s: %v", key, err)
		}
		n++
	}
	return n
}

// TestDownload_VerboseListsEachFile: --verbose lists every file the download
// selects.
func TestDownload_VerboseListsEachFile(t *testing.T) {
	url := uploadTree(t, "download-verbose", map[string]string{
		"verbose-one.txt": "cargoship-download-verbose-one\n",
		"verbose-two.txt": "cargoship-download-verbose-two\n",
	})
	quiet := runCargoship(t, "download", url, t.TempDir(), "--region", "us-east-1")
	loud := runCargoship(t, "download", url, t.TempDir(), "--region", "us-east-1", "--verbose")
	for _, name := range []string{"verbose-one.txt", "verbose-two.txt"} {
		if !strings.Contains(loud, name) {
			t.Errorf("download --verbose doesn't list %s:\n%s", name, loud)
		}
		if strings.Contains(quiet, name) {
			t.Errorf("download without --verbose lists %s, so --verbose adds nothing:\n%s", name, quiet)
		}
	}
}

// TestShell_GetReportsAFailedFile: get of a file whose object is gone said
// nothing at all.
func TestShell_GetReportsAFailedFile(t *testing.T) {
	const bucket = "shell-get-failure"
	url := uploadTree(t, bucket, map[string]string{"shell-gone.txt": "cargoship-shell-get-gone\n"})
	if n := removeObjectsNamed(t, bucket, "shell-gone.txt"); n != 1 {
		t.Fatalf("deleted %d objects for shell-gone.txt, want 1", n)
	}
	// The shell splits a line on white space, and a temp directory's path can
	// hold a space, so get's destination is relative to the shell's directory.
	t.Chdir(t.TempDir())
	got := runShell(t, url, "get shell-gone.txt restored")
	if !strings.Contains(got, "shell-gone.txt: failed to restore") {
		t.Errorf("get of a file that failed to restore must say so:\n%s", got)
	}
	if strings.Contains(got, "Restored →") {
		t.Errorf("get must not report a failed file restored:\n%s", got)
	}
}

// TestShell_BrowsesARealArchive: a real upload records each file's absolute
// source path, which the shell's filesystem never matched, so ls at the root
// panicked and stat, cat, head and get found no file. The shell now browses
// the dataset-relative tree a restore writes.
func TestShell_BrowsesARealArchive(t *testing.T) {
	url := uploadTree(t, "shell-real-archive", map[string]string{
		"top.txt":        "cargoship-shell-top\n",
		"sub/nested.txt": "cargoship-shell-nested\n",
	})
	// get's destination is the shell's directory: the shell splits a line on
	// white space, and a temp directory's path can hold a space.
	dest := t.TempDir()
	t.Chdir(dest)
	got := runShell(t, url, "ls", "ls sub", "cat sub/nested.txt", "get top.txt .")
	if strings.Contains(got, "panic:") {
		t.Fatalf("the shell panicked:\n%s", got)
	}
	for _, want := range []string{"top.txt", "sub/", "nested.txt", "cargoship-shell-nested", "Restored →"} {
		if !strings.Contains(got, want) {
			t.Errorf("shell output lacks %q:\n%s", want, got)
		}
	}
	if findFileByBaseOrEmpty(dest, "top.txt") == "" {
		t.Errorf("get top.txt restored nothing into %s", dest)
	}
}

// runShell runs the shell on url with the given commands, then exit, and
// returns its output.
func runShell(t *testing.T, url string, commands ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, cargoshipBin, "shell", url, "--region", "us-east-1")
	cmd.Stdin = strings.NewReader(strings.Join(commands, "\n") + "\nexit\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("shell failed: %v\n%s", err, out)
	}
	return string(out)
}
