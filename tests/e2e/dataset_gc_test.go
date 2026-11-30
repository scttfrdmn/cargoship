//go:build e2e

// End-to-end regressions for dataset garbage collection (`dataset prune` and
// `delete`), driven through the real binary against the in-process emulator.
package e2e

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// gcSync runs `cargoship sync src dest` and returns the new upload's ID.
func gcSync(t *testing.T, src, dest string) string {
	t.Helper()
	out := runCargoship(t, "sync", src, dest, "--region", "us-east-1")
	m := syncUploadID.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no upload ID in the sync output:\n%s", out)
	}
	return m[1]
}

// gcMoveObject moves one object within bucket.
func gcMoveObject(t *testing.T, bucket, from, to string) {
	t.Helper()
	ctx := context.Background()
	client := fixtureS3Client()
	if _, err := client.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(bucket),
		CopySource: aws.String(bucket + "/" + from), Key: aws.String(to)}); err != nil {
		t.Fatalf("copy %s to %s: %v", from, to, err)
	}
	if _, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(from)}); err != nil {
		t.Fatalf("delete %s: %v", from, err)
	}
}

// gcRestoreAll restores a whole upload or dataset version (restore args after
// the destination) and checks every file in want, by base name.
func gcRestoreAll(t *testing.T, want map[string]string, args ...string) {
	t.Helper()
	dir := t.TempDir()
	full := append([]string{"restore", args[0], dir}, args[1:]...)
	full = append(full, "--all", "--region", "us-east-1")
	if out, err := runCargoshipAllowErr(t, full...); err != nil {
		t.Fatalf("cargoship %v failed: %v\n%s", full, err, out)
	}
	for name, content := range want {
		path := findFileByBaseOrEmpty(dir, name)
		if path == "" {
			t.Errorf("restore %v is missing %s", args, name)
			continue
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if string(got) != content {
			t.Errorf("restore %v: %s = %q, want %q", args, name, got, content)
		}
	}
}

// TestPrune_ForkedDatasetKeepsEveryKeptVersionRestorable is the #1019
// regression. v1←v2←v3, then v4a←v3 and v4b←v3 (two writers syncing from the
// same parent). keep-last 2 keeps both v4s; only the older was compacted, so the
// HEAD (v4b) still chained through the deleted v3 and could not be restored.
func TestPrune_ForkedDatasetKeepsEveryKeptVersionRestorable(t *testing.T) {
	const bucket = "prune-forked-dataset"
	if err := createBucket(substrateURL, bucket); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	src := t.TempDir()
	dest := "s3://" + bucket + "/ds"
	files := map[string]string{
		"base.txt":  "cargoship-fork-base\n",
		"two.txt":   "cargoship-fork-two-v2\n",
		"three.txt": "cargoship-fork-three-v3\n",
	}
	writeFile(t, filepath.Join(src, "base.txt"), files["base.txt"])
	v1 := gcSync(t, src, dest)
	writeFile(t, filepath.Join(src, "two.txt"), files["two.txt"])
	gcSync(t, src, dest)
	writeFile(t, filepath.Join(src, "three.txt"), files["three.txt"])
	gcSync(t, src, dest)

	const fourA, fourB = "cargoship-fork-four-a\n", "cargoship-fork-four-b-longer\n"
	writeFile(t, filepath.Join(src, "four-a.txt"), fourA)
	v4a := gcSync(t, src, dest)

	// The second writer never sees v4a: hide its manifest while it syncs.
	v4aManifest := "ds/uploads/" + v4a + "/manifest.json.gz"
	gcMoveObject(t, bucket, v4aManifest, "hidden/"+v4a+".json.gz")
	if err := os.Remove(filepath.Join(src, "four-a.txt")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(src, "four-b.txt"), fourB)
	v4b := gcSync(t, src, dest)
	gcMoveObject(t, bucket, "hidden/"+v4a+".json.gz", v4aManifest)

	headFiles := map[string]string{"four-b.txt": fourB}
	forkFiles := map[string]string{"four-a.txt": fourA}
	for k, v := range files {
		headFiles[k], forkFiles[k] = v, v
	}
	gcRestoreAll(t, headFiles, dest, "--dataset-id", v1) // the fixture is sound

	runCargoship(t, "dataset", "prune", dest, "--dataset-id", v1, "--keep-last", "2", "--force", "--region", "us-east-1")

	gcRestoreAll(t, headFiles, dest, "--dataset-id", v1)
	gcRestoreAll(t, headFiles, dest+"/uploads/"+v4b)
	gcRestoreAll(t, forkFiles, dest+"/uploads/"+v4a)
}
