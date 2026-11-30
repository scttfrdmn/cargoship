//go:build e2e

// End-to-end checks for verify's reporting (#1046): an empty upload, and an
// archived (unrestored GLACIER) chunk.
package e2e

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// TestVerify_EmptyUploadExplainsItself: an upload of an empty directory
// failed verify --deep with no reason given.
func TestVerify_EmptyUploadExplainsItself(t *testing.T) {
	const bucket = "verify-empty-upload"
	if err := createBucket(substrateURL, bucket); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	src := t.TempDir()
	out, err := runCargoshipAllowErr(t, "upload", src, "s3://"+bucket+"/archives", "--region", "us-east-1")
	t.Logf("upload of an empty directory (err=%v):\n%s", err, out)
	if err != nil {
		t.Skip("upload refuses an empty directory, so there is no empty upload to verify")
	}
	url := "s3://" + bucket + "/archives/uploads/" + extractUploadID(t, out)

	out, err = runCargoshipAllowErr(t, "verify", url, "--region", "us-east-1")
	t.Logf("verify (err=%v):\n%s", err, out)
	if !strings.Contains(out, "records no files") {
		t.Errorf("verify of an empty upload should say it records no files:\n%s", out)
	}

	out, err = runCargoshipAllowErr(t, "verify", url, "--deep", "--region", "us-east-1")
	t.Logf("verify --deep (err=%v):\n%s", err, out)
	if err == nil {
		t.Errorf("verify --deep passed an upload with nothing to verify:\n%s", out)
	}
	if !strings.Contains(out, "records no files") {
		t.Errorf("verify --deep of an empty upload should say why it fails:\n%s", out)
	}
}

// TestVerify_ArchivedChunkIsNotMissing: verify --deep reported an unrestored
// GLACIER chunk as MISSING.
func TestVerify_ArchivedChunkIsNotMissing(t *testing.T) {
	const bucket, prefix = "verify-archived-chunk", "archives"
	if err := createBucket(substrateURL, bucket); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	src := t.TempDir()
	for _, name := range []string{"archived-a.bin", "archived-b.bin"} {
		// Average >= 5 MB, so the upload is chunked.
		if err := os.WriteFile(filepath.Join(src, name), patterned("cargoship-archived-"+name+"-", 6*1024*1024), 0o644); err != nil {
			t.Fatalf("write source: %v", err)
		}
	}
	out := runCargoship(t, "upload", src, "s3://"+bucket+"/"+prefix, "--region", "us-east-1")
	id := extractUploadID(t, out)
	m := readUploadManifest(t, bucket, prefix, id)
	if len(m.Chunks) == 0 {
		t.Fatalf("upload %s has no chunks; the test needs a chunked upload", id)
	}

	// Move every chunk to GLACIER, as a lifecycle rule would.
	ctx := context.Background()
	c := fixtureS3Client()
	for _, ch := range m.Chunks {
		key := prefix + "/" + strings.TrimPrefix(ch.S3Key, prefix+"/")
		obj, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		if err != nil {
			t.Fatalf("get chunk %s: %v", key, err)
		}
		body := readAllAndClose(t, obj)
		if _, err := c.PutObject(ctx, &s3.PutObjectInput{
			Bucket: aws.String(bucket), Key: aws.String(key),
			Body: bytes.NewReader(body), StorageClass: s3types.StorageClassGlacier,
		}); err != nil {
			t.Fatalf("put chunk %s as GLACIER: %v", key, err)
		}
	}

	url := "s3://" + bucket + "/" + prefix + "/uploads/" + id
	out, err := runCargoshipAllowErr(t, "verify", url, "--deep", "--region", "us-east-1")
	if err == nil {
		t.Errorf("verify --deep passed an archive it could not read:\n%s", out)
	}
	if strings.Contains(out, "MISSING") {
		t.Errorf("an archived chunk is present, not MISSING:\n%s", out)
	}
	for _, want := range []string{"ARCHIVED", "GLACIER", "restore"} {
		if !strings.Contains(out, want) {
			t.Errorf("verify --deep output should mention %q:\n%s", want, out)
		}
	}
}
