//go:build e2e

// End-to-end regressions for what restore reports (#1119): the dry run's data
// total, and the banner over a restore in which some files failed.
package e2e

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// corruptObjectsContaining replaces the body of every object in bucket whose
// key contains sub with a few bytes of junk, and returns how many it replaced.
// The objects still exist, so the restore's Glacier pre-flight passes and the
// damage is found by the restore itself.
func corruptObjectsContaining(t *testing.T, bucket, sub string) int {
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
		if !strings.Contains(key, sub) {
			continue
		}
		if _, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key),
			Body: strings.NewReader("cargoship-corrupted")}); err != nil {
			t.Fatalf("corrupt %s: %v", key, err)
		}
		n++
	}
	return n
}

// dryRunDataLine returns the dry run's data total: "Data (compressed)" for
// chunks, "Data (stored)" for a direct upload's files (#1310).
func dryRunDataLine(t *testing.T, out string) string {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "Data (compressed):") || strings.Contains(line, "Data (stored):") {
			return strings.TrimSpace(line)
		}
	}
	t.Fatalf("no data total in the dry run:\n%s", out)
	return ""
}

// TestRestore_DryRunTotalsPrefixedArchives: the dry run summed the chunks
// whose RAW key matched a RESOLVED key, which never happens under a prefix, so
// a prefixed archive's dry run always reported 0 B. A direct upload has no
// chunks at all and reported 0 B too (#1119).
func TestRestore_DryRunTotalsPrefixedArchives(t *testing.T) {
	t.Run("direct", func(t *testing.T) {
		url := uploadTree(t, "restore-dryrun-direct", map[string]string{
			"dry-a.txt": "cargoship-dry-run-total-a\n",
			"dry-b.txt": "cargoship-dry-run-total-b\n",
		})
		out := runCargoship(t, "restore", url, t.TempDir(), "--all", "--dry-run", "--region", "us-east-1")
		if line := dryRunDataLine(t, out); strings.HasSuffix(line, " 0 B") {
			t.Errorf("a dry run of 52 bytes of files reports %q", line)
		}
	})
	t.Run("chunked", func(t *testing.T) {
		big := make([]byte, 6*1024*1024) // over the direct-upload heuristic
		for i := range big {
			big[i] = byte(i % 251)
		}
		url := uploadTree(t, "restore-dryrun-chunked", map[string]string{
			"dry-big-a.bin": string(big),
			"dry-big-b.bin": string(big),
		})
		out := runCargoship(t, "restore", url, t.TempDir(), "--all", "--dry-run", "--region", "us-east-1")
		if line := dryRunDataLine(t, out); strings.HasSuffix(line, " 0 B") {
			t.Errorf("a dry run of a chunked archive under a prefix reports %q", line)
		}
	})
}

// TestRestore_PartialFailureIsNotComplete: a restore in which some files
// failed printed "Restore complete!" above its failure count. The exit code
// was already right; the banner now agrees with it (#1119).
func TestRestore_PartialFailureIsNotComplete(t *testing.T) {
	const bucket = "restore-partial-banner"
	url := uploadTree(t, bucket, map[string]string{
		"kept-file.txt": "cargoship-partial-kept\n",
		"lost-file.txt": "cargoship-partial-lost\n",
	})
	if n := corruptObjectsContaining(t, bucket, "lost-file.txt"); n != 1 {
		t.Fatalf("corrupted %d objects for lost-file.txt, want 1", n)
	}

	dest := t.TempDir()
	out, err := runCargoshipAllowErr(t, "restore", url, dest, "--all", "--region", "us-east-1")
	if err == nil {
		t.Fatalf("a restore with a failed file exited 0:\n%s", out)
	}
	if strings.Contains(out, "Restore complete") {
		t.Errorf("a partial restore must not report itself complete:\n%s", out)
	}
	if !strings.Contains(out, "Restore incomplete") {
		t.Errorf("a partial restore should say it is incomplete:\n%s", out)
	}
	if _, statErr := os.Stat(findFileByBase(t, dest, "kept-file.txt")); statErr != nil {
		t.Errorf("the intact file should still be restored: %v", statErr)
	}
	if p := findFileByBaseOrEmpty(dest, "lost-file.txt"); p != "" {
		t.Errorf("the corrupted file must not be restored: %s", filepath.Base(p))
	}
}
