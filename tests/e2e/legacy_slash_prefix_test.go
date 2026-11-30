//go:build e2e

// End-to-end regression for #1105: a chunked archive synced to a prefix typed
// with a trailing slash (`sync … s3://b/p/`, the form the sync guide uses)
// before #1012 could not be restored or deep-verified.
//
// The pipeline joined the prefix as typed, so the chunks went to
// `p//uploads/<id>/shard-*`, and the manifest recorded the prefix as "p/". Every
// reader resolves chunk keys against the TRIMMED prefix, so it asked for
// `p/uploads/<id>/…`, a different S3 object: the Glacier pre-flight HeadObject
// 404'd and the restore exited 1 with nothing written.
//
// The layout is built explicitly, not by syncing to "p/": once #1012's writer
// fix lands a slashed sync writes normalized keys, and this test would then pass
// without exercising the read-side fallback at all.
package e2e

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// legacySlashedArchive syncs a chunked tree to bucket/prefix and rewrites it
// into the layout a pre-#1012 sync to "s3://bucket/prefix/" produced: every
// object of the upload under "<prefix>//uploads/<id>/", and a manifest that
// records the prefix as "<prefix>/". It returns the upload ID and the source
// files by name.
func legacySlashedArchive(t *testing.T, bucket, prefix string) (uploadID string, files map[string][]byte) {
	t.Helper()
	if err := createBucket(substrateURL, bucket); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	// Big enough (average >= 5 MB) that the upload is chunked, not direct.
	// Patterned after a fixed prefix so it compresses well and no file starts
	// with a magic number.
	src := t.TempDir()
	files = make(map[string][]byte)
	for i, name := range []string{"legacy-a.bin", "legacy-b.bin"} {
		data := []byte(fmt.Sprintf("cargoship-legacy-slash-%d-", i))
		for len(data) < 6*1024*1024 {
			data = append(data, byte(len(data)%251))
		}
		if err := os.WriteFile(filepath.Join(src, name), data, 0o644); err != nil {
			t.Fatalf("write source: %v", err)
		}
		files[name] = data
	}
	out := runCargoship(t, "sync", src, "s3://"+bucket+"/"+prefix, "--region", "us-east-1")
	m := syncUploadID.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no upload ID in the sync output:\n%s", out)
	}
	uploadID = m[1]

	ctx := context.Background()
	client := fixtureS3Client()
	from := prefix + "/uploads/" + uploadID + "/"
	to := prefix + "//uploads/" + uploadID + "/"
	page, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(from)})
	if err != nil {
		t.Fatalf("list %s: %v", from, err)
	}
	chunks := 0
	for _, obj := range page.Contents {
		key := aws.ToString(obj.Key)
		body, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		if err != nil {
			t.Fatalf("get %s: %v", key, err)
		}
		data := readAllAndClose(t, body)
		name := strings.TrimPrefix(key, from)
		switch {
		case name == manifest.ManifestFileNameGZ:
			data = slashManifestPrefix(t, data, prefix)
		case strings.HasPrefix(name, "shard-"):
			chunks++
		}
		// Delete before the put: the emulator stores "p//k" and "p/k" in one
		// body file, so deleting the original after the put would empty the
		// moved object.
		if _, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)}); err != nil {
			t.Fatalf("delete %s: %v", key, err)
		}
		if _, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(to + name), Body: bytes.NewReader(data)}); err != nil {
			t.Fatalf("put %s: %v", to+name, err)
		}
	}
	// The move must leave nothing at the normalized location, or a reader that
	// never tries the slashed one would pass.
	left, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(from)})
	if err != nil {
		t.Fatalf("list %s: %v", from, err)
	}
	if len(left.Contents) != 0 {
		t.Fatalf("%d object(s) still under %s after the move", len(left.Contents), from)
	}
	if chunks == 0 {
		t.Fatalf("the upload under %s has no chunk objects, so it was not chunked and the test would prove nothing", from)
	}
	return uploadID, files
}

// slashManifestPrefix rewrites a manifest's prefix the way a pre-#1012 writer
// recorded "s3://bucket/<prefix>/": verbatim, with the trailing slash.
func slashManifestPrefix(t *testing.T, raw []byte, prefix string) []byte {
	t.Helper()
	m, err := manifest.FromJSONCompressed(raw)
	if err != nil {
		t.Fatalf("parse manifest: %v", err)
	}
	if len(m.Chunks) == 0 {
		t.Fatal("manifest records no chunks")
	}
	m.Prefix = prefix + "/"
	for i := range m.Shards {
		m.Shards[i].Prefix = fmt.Sprintf("%s//uploads/%s/shard-%d", prefix, m.UploadID, m.Shards[i].ID)
	}
	out, err := m.ToJSONCompressed()
	if err != nil {
		t.Fatalf("encode manifest: %v", err)
	}
	return out
}

// TestLegacySlashedPrefix_RestoresAndDeepVerifies is the #1105 regression.
func TestLegacySlashedPrefix_RestoresAndDeepVerifies(t *testing.T) {
	const bucket = "legacy-slashed-prefix"
	uploadID, files := legacySlashedArchive(t, bucket, "backups")
	// The URL the pre-#1012 sync printed for this upload.
	url := "s3://" + bucket + "/backups//uploads/" + uploadID

	if out, err := runCargoshipAllowErr(t, "verify", url, "--deep", "--region", "us-east-1"); err != nil {
		t.Errorf("verify --deep of a chunked archive synced to a slashed prefix failed: %v\n%s", err, out)
	}

	restoreDir := t.TempDir()
	out, err := runCargoshipAllowErr(t, "restore", url, restoreDir, "--all", "--region", "us-east-1")
	if err != nil {
		t.Fatalf("restore --all of a chunked archive synced to a slashed prefix failed: %v\n%s", err, out)
	}
	for name, want := range files {
		got, err := os.ReadFile(findFileByBase(t, restoreDir, name))
		if err != nil {
			t.Fatalf("read restored %s: %v", name, err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("restored %s differs from the source (%d bytes vs %d)", name, len(got), len(want))
		}
	}

	// download and a single-file restore read through the same extractor.
	one := t.TempDir()
	if out, err := runCargoshipAllowErr(t, "download", url, one, "--region", "us-east-1"); err != nil {
		t.Errorf("download of a chunked archive synced to a slashed prefix failed: %v\n%s", err, out)
	} else if findFileByBaseOrEmpty(one, "legacy-a.bin") == "" {
		t.Errorf("download wrote no legacy-a.bin")
	}
}

// TestLegacySlashedPrefix_MissingChunkStaysLoud: with a chunk gone from both
// locations the restore and the deep verify fail and name the chunk.
func TestLegacySlashedPrefix_MissingChunkStaysLoud(t *testing.T) {
	const bucket = "legacy-slashed-missing"
	uploadID, _ := legacySlashedArchive(t, bucket, "backups")
	ctx := context.Background()
	client := fixtureS3Client()
	page, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String("backups//uploads/" + uploadID + "/shard-")})
	if err != nil {
		t.Fatalf("list chunks: %v", err)
	}
	if len(page.Contents) == 0 {
		t.Fatal("no chunk objects to delete")
	}
	for _, obj := range page.Contents {
		if _, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: obj.Key}); err != nil {
			t.Fatalf("delete %s: %v", aws.ToString(obj.Key), err)
		}
	}
	url := "s3://" + bucket + "/backups//uploads/" + uploadID

	// Both failures name the chunk at both of the locations that were tried.
	legacy := "backups//uploads/" + uploadID + "/shard-0/chunk-"
	out, err := runCargoshipAllowErr(t, "restore", url, t.TempDir(), "--all", "--region", "us-east-1")
	if err == nil {
		t.Fatalf("restore with every chunk deleted exited 0:\n%s", out)
	}
	if !strings.Contains(out, "backups/uploads/"+uploadID+"/shard-0/chunk-") || !strings.Contains(out, legacy) {
		t.Errorf("the restore failure should name the missing chunk at both locations:\n%s", out)
	}
	out, err = runCargoshipAllowErr(t, "verify", url, "--deep", "--region", "us-east-1")
	if err == nil {
		t.Fatalf("verify --deep with every chunk deleted passed:\n%s", out)
	}
	if !strings.Contains(out, legacy) {
		t.Errorf("the verify failure should name the chunk's legacy location too:\n%s", out)
	}
	if !strings.Contains(out, "2 missing, 0 unverifiable (of 2 files)") {
		t.Errorf("each file of the missing chunk should be counted missing once:\n%s", out)
	}
}
