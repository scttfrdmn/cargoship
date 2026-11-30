//go:build e2e

// End-to-end regression for #1021: `dataset prune` deleted
// <prefix>/uploads/<pruned>/manifest.json without asking whether a kept
// version references that key.
//
// Before #1020 a direct upload stored a root-level source file at
// uploads/<id>/<relpath>, so a file named manifest.json (a PWA, a `docker save`
// tree, many dataset formats) sat at exactly the key prune deletes as the
// pruned version's uncompressed manifest. When that file was unchanged since the
// pruned version, a kept version still read it from there, and prune made the
// HEAD unrestorable. Archives written with that layout still exist.
package e2e

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// syncVersion runs `cargoship sync src dest` and returns the new upload's ID.
func syncVersion(t *testing.T, src, dest string) string {
	t.Helper()
	out := runCargoship(t, "sync", src, dest, "--region", "us-east-1")
	m := syncUploadID.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no upload ID in the sync output:\n%s", out)
	}
	return m[1]
}

// toPre1020DirectLayout moves a direct upload's objects from
// uploads/<id>/files/<rel> to the layout written before #1020,
// uploads/<id>/<rel>, and records those keys in its manifest.
func toPre1020DirectLayout(t *testing.T, bucket, prefix, uploadID string) {
	t.Helper()
	ctx := context.Background()
	client := fixtureS3Client()
	m, err := manifest.DownloadFromS3(ctx, client, bucket, prefix, uploadID)
	if err != nil {
		t.Fatalf("read manifest %s: %v", uploadID, err)
	}
	if len(m.Chunks) != 0 {
		t.Fatalf("upload %s is chunked; this fixture needs a direct upload", uploadID)
	}
	base := prefix + "/uploads/" + uploadID + "/"
	for i, f := range m.Files {
		rel, ok := strings.CutPrefix(f.S3Key, base+"files/")
		if !ok {
			t.Fatalf("unexpected direct key %s", f.S3Key)
		}
		oldKey := base + rel
		if _, err := client.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(bucket),
			CopySource: aws.String(bucket + "/" + f.S3Key), Key: aws.String(oldKey)}); err != nil {
			t.Fatalf("copy %s: %v", f.S3Key, err)
		}
		if _, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(f.S3Key)}); err != nil {
			t.Fatalf("delete %s: %v", f.S3Key, err)
		}
		m.Files[i].S3Key = oldKey
	}
	if err := m.UploadToS3(ctx, client, true); err != nil {
		t.Fatalf("rewrite manifest %s: %v", uploadID, err)
	}
}

// TestPrune_KeepsAKeptVersionsFileAtAPrunedManifestKey is the #1021 regression.
// v1 stores manifest.json at uploads/<v1>/manifest.json; v2 and v3 never change
// it, so after `prune --keep-last 2` the kept HEAD still reads it from there.
func TestPrune_KeepsAKeptVersionsFileAtAPrunedManifestKey(t *testing.T) {
	const bucket = "prune-keep-manifest-named-file"
	if err := createBucket(substrateURL, bucket); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	const pwa = `{"name":"cargoship-prune-fixture","start_url":"/"}` + "\n"
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "manifest.json"), pwa)
	writeFile(t, filepath.Join(src, "app.txt"), "cargoship-prune-app-v1\n")
	dest := "s3://" + bucket + "/ds"

	v1 := syncVersion(t, src, dest)
	toPre1020DirectLayout(t, bucket, "ds", v1)
	writeFile(t, filepath.Join(src, "app.txt"), "cargoship-prune-app-version-2\n")
	syncVersion(t, src, dest)
	writeFile(t, filepath.Join(src, "extra.txt"), "cargoship-prune-extra-v3\n")
	syncVersion(t, src, dest)

	collision := "ds/uploads/" + v1 + "/manifest.json"
	headObject(t, bucket, collision) // the fixture really has the old layout

	runCargoship(t, "dataset", "prune", dest, "--dataset-id", v1, "--keep-last", "2", "--force", "--region", "us-east-1")

	restoreDir := t.TempDir()
	if out, err := runCargoshipAllowErr(t, "restore", dest, restoreDir, "--dataset-id", v1, "--all", "--region", "us-east-1"); err != nil {
		t.Fatalf("restore of the kept HEAD failed after prune:\n%s", out)
	}
	got, err := os.ReadFile(findFileByBase(t, restoreDir, "manifest.json"))
	if err != nil {
		t.Fatalf("read restored manifest.json: %v", err)
	}
	if string(got) != pwa {
		t.Fatalf("restored manifest.json = %q, want %q", got, pwa)
	}
	// The pruned version's real manifest and its superseded app.txt are gone.
	for _, key := range []string{"ds/uploads/" + v1 + "/manifest.json.gz", "ds/uploads/" + v1 + "/app.txt"} {
		if objectExists(t, bucket, key) {
			t.Errorf("%s survived the prune; it is no kept version's object", key)
		}
	}
}

// headObject fails the test unless key exists in bucket.
func headObject(t *testing.T, bucket, key string) {
	t.Helper()
	if !objectExists(t, bucket, key) {
		t.Fatalf("expected object s3://%s/%s to exist", bucket, key)
	}
}

// objectExists reports whether key exists in bucket.
func objectExists(t *testing.T, bucket, key string) bool {
	t.Helper()
	_, err := fixtureS3Client().HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	return err == nil
}
