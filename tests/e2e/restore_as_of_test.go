//go:build e2e

// End-to-end regression for #1043's date half: restore --as-of YYYY-MM-DD
// read the date as UTC, so west of UTC "as of today" could pick yesterday's
// version, or no version at all.
package e2e

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRestore_AsOfIsALocalDate runs restore in UTC-8 against a version made
// at 20:00 local time on 2026-03-10, which is 04:00 UTC on 2026-03-11.
// --as-of 2026-03-10 must find it: it was made on that day where the user is.
// Read as a UTC date, the 10th ended eight hours before the version existed.
func TestRestore_AsOfIsALocalDate(t *testing.T) {
	const bucket = "restore-as-of-local"
	if err := createBucket(substrateURL, bucket); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	ctx := context.Background()
	client := fixtureS3Client()
	const uploadID = "20260311-asof0001"
	chunkKey := "uploads/" + uploadID + "/shard-0/chunk-0.tar.zst"
	body := []byte("cargoship-as-of-local-chunk")
	if _, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket),
		Key: aws.String("archive/" + chunkKey), Body: bytes.NewReader(body)}); err != nil {
		t.Fatalf("put chunk: %v", err)
	}
	m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: uploadID, Bucket: bucket, Prefix: "archive",
		DatasetID: "ds-as-of", VersionOrdinal: 1, SourcePath: "/src",
		CreatedAt:  time.Date(2026, 3, 11, 4, 0, 0, 0, time.UTC),
		TotalFiles: 1, TotalChunks: 1,
		Files:  []manifest.FileEntry{{Path: "/src/a.txt", Size: int64(len(body)), S3Key: chunkKey}},
		Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: chunkKey, FileCount: 1, CompressedSize: int64(len(body))}}}
	if err := m.UploadToS3(ctx, client, true); err != nil {
		t.Fatalf("upload manifest: %v", err)
	}

	run := func(asOf string) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, cargoshipBin, "restore", "s3://"+bucket+"/archive", t.TempDir(),
			"--dataset-id", "ds-as-of", "--as-of", asOf, "--all", "--dry-run", "--region", "us-east-1")
		cmd.Env = append(os.Environ(), "TZ=Etc/GMT+8") // UTC-8: POSIX signs are inverted
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	out, err := run("2026-03-10")
	if err != nil {
		t.Fatalf("--as-of the local day the version was made found nothing: %v\n%s", err, out)
	}
	if !strings.Contains(out, "restoring v1") {
		t.Errorf("--as-of 2026-03-10 should select v1:\n%s", out)
	}
	// The day before is still before the version, in any zone.
	if out, err := run("2026-03-09"); err == nil {
		t.Errorf("--as-of the day before the version should find none:\n%s", out)
	}
}
