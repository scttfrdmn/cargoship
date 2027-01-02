//go:build e2e

// End-to-end regressions for delete and prune at a bucket root after #1012:
// root manifests live at uploads/<id>/, and archives written before it keep
// theirs at /uploads/<id>/. delete and prune built manifest keys by hand as
// "<prefix>/uploads/<id>/…", which at a bucket root names only the legacy
// location, and listed only one of the two.
package e2e

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// rootRun runs cargoship with stdin as its standard input and returns the
// combined output and the exit error.
func rootRun(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, cargoshipBin, args...)
	cmd.Env = os.Environ()
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// rootKeys lists every key in bucket under prefix.
func rootKeys(t *testing.T, bucket, prefix string) []string {
	t.Helper()
	var keys []string
	p := s3.NewListObjectsV2Paginator(fixtureS3Client(), &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(prefix)})
	for p.HasMorePages() {
		page, err := p.NextPage(context.Background())
		if err != nil {
			t.Fatalf("list %s: %v", prefix, err)
		}
		for _, o := range page.Contents {
			keys = append(keys, aws.ToString(o.Key))
		}
	}
	return keys
}

// rootSync syncs src to the root of bucket and returns the upload ID.
func rootSync(t *testing.T, src, bucket string) string {
	t.Helper()
	out := runCargoship(t, "sync", src, "s3://"+bucket, "--region", "us-east-1")
	m := syncUploadID.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no upload ID in the sync output:\n%s", out)
	}
	return m[1]
}

// rootThreeVersions syncs three versions of a small tree to the root of bucket.
func rootThreeVersions(t *testing.T, bucket string) (ids [3]string, head map[string]string) {
	t.Helper()
	if err := createBucket(substrateURL, bucket); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	src := t.TempDir()
	head = map[string]string{
		"base.txt": "cargoship-root-base\n",
		"a.txt":    "cargoship-root-a-version-two\n",
		"c.txt":    "cargoship-root-c-v3\n",
	}
	writeFile(t, filepath.Join(src, "base.txt"), head["base.txt"])
	writeFile(t, filepath.Join(src, "a.txt"), "cargoship-root-a-v1\n")
	ids[0] = rootSync(t, src, bucket)
	writeFile(t, filepath.Join(src, "a.txt"), head["a.txt"])
	ids[1] = rootSync(t, src, bucket)
	writeFile(t, filepath.Join(src, "c.txt"), head["c.txt"])
	ids[2] = rootSync(t, src, bucket)
	return ids, head
}

// rootRestoreAll restores url with extra (at a bucket root, the bucket plus
// --dataset-id) and checks every file in want by base name.
func rootRestoreAll(t *testing.T, want map[string]string, url string, extra ...string) {
	t.Helper()
	dir := t.TempDir()
	args := append([]string{"restore", url, dir, "--all", "--region", "us-east-1"}, extra...)
	if out, err := runCargoshipAllowErr(t, args...); err != nil {
		t.Fatalf("cargoship %v failed: %v\n%s", args, err, out)
	}
	for name, content := range want {
		path := findFileByBaseOrEmpty(dir, name)
		if path == "" {
			t.Errorf("restore %s is missing %s", url, name)
			continue
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != content {
			t.Errorf("restore %s: %s = %q (%v), want %q", url, name, got, err, content)
		}
	}
}

// TestBucketRoot_DeleteRemovesTheManifest: delete of a bucket-root upload
// removed its data and left its manifest at uploads/<id>/, because it deleted
// /uploads/<id>/manifest.json.gz, where #1012 no longer writes it.
func TestBucketRoot_DeleteRemovesTheManifest(t *testing.T) {
	const bucket = "root-delete-manifest"
	if err := createBucket(substrateURL, bucket); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "only.txt"), "cargoship-root-delete\n")
	id := rootSync(t, src, bucket)
	if len(rootKeys(t, bucket, "uploads/"+id+"/")) == 0 {
		t.Fatalf("the upload stored nothing under uploads/%s/", id)
	}

	if out, err := rootRun(t, "yes\n", "delete", "--bucket", bucket, "--upload-id", id, "--region", "us-east-1"); err != nil {
		t.Fatalf("delete failed: %v\n%s", err, out)
	}
	if left := rootKeys(t, bucket, "uploads/"+id+"/"); len(left) != 0 {
		t.Errorf("delete left objects of the upload behind: %v", left)
	}
}

// TestBucketRoot_PruneCompletes: prune at a bucket root backed up the HEAD's
// manifest from /uploads/<id>/, where #1012 no longer writes it, so compaction
// failed; and its pruned manifests were deleted at the legacy key only.
func TestBucketRoot_PruneCompletes(t *testing.T) {
	const bucket = "root-prune"
	ids, head := rootThreeVersions(t, bucket)

	if out, err := rootRun(t, "", "dataset", "prune", "s3://"+bucket, "--dataset-id", ids[0], "--keep-last", "1", "--force", "--region", "us-east-1"); err != nil {
		t.Fatalf("prune at a bucket root failed: %v\n%s", err, out)
	}
	for _, id := range ids[:2] {
		if left := rootKeys(t, bucket, "uploads/"+id+"/manifest"); len(left) != 0 {
			t.Errorf("pruned version %s's manifest survived: %v", id, left)
		}
	}
	rootRestoreAll(t, head, "s3://"+bucket, "--dataset-id", ids[0])
}

// TestBucketRoot_ManifestsWhereAReleaseBefore1012StoredThemAreRefused: an
// archive written before #1012 keeps its root manifests at /uploads/<id>/.
// delete listed only uploads/, so it saw no version chaining through v1 and
// deleted it; prune compacted from there until v0.58.0. No release since
// reads an upload there (#3167): delete and prune each find one with a LIST
// of one key in /uploads/, and refuse, exit 1 in the format floor's terms,
// naming it, with nothing changed.
func TestBucketRoot_ManifestsWhereAReleaseBefore1012StoredThemAreRefused(t *testing.T) {
	const bucket = "root-legacy-manifests"
	ids, _ := rootThreeVersions(t, bucket)
	for _, id := range ids {
		from := "uploads/" + id + "/manifest.json.gz"
		ctx := context.Background()
		client := fixtureS3Client()
		obj, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(from)})
		if err != nil {
			t.Fatalf("get %s: %v", from, err)
		}
		body := readAllAndClose(t, obj)
		// Delete first: the emulator stores "uploads/x" and "/uploads/x" in one
		// file, so deleting the new key after writing the legacy one loses both.
		if _, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(from)}); err != nil {
			t.Fatalf("delete %s: %v", from, err)
		}
		if _, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String("/" + from),
			Body: bytes.NewReader(body)}); err != nil {
			t.Fatalf("put %s at the legacy key: %v", from, err)
		}
	}
	before := strings.Join(listKeys(t, bucket, ""), "\n")
	found := "s3://" + bucket + "//uploads/" + ids[0] + "/"

	out := runRefused(t, "delete", "--bucket", bucket, "--upload-id", ids[0], "--region", "us-east-1", "--yes")
	assertRemovedLayoutRefusal(t, out, found)
	out = runRefused(t, "dataset", "prune", "s3://"+bucket, "--dataset-id", ids[0], "--keep-last", "1", "--force",
		"--region", "us-east-1")
	assertRemovedLayoutRefusal(t, out, "s3://"+bucket+"//uploads/")
	if after := strings.Join(listKeys(t, bucket, ""), "\n"); after != before {
		t.Errorf("a refused delete or prune changed the bucket:\nbefore %q\nafter  %q", before, after)
	}
}
