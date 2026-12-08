//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDelete_ReChecksDropsAfterThePrompt pins #1891's re-check after the
// confirmation prompt, as #1025 re-checks the dependents. v1 is its
// dataset's only version, so its delete drops nothing another version
// keeps. But while the operator reads the prompt, b.txt is deleted from the
// source and sync --force writes a full version that leaves it out, without
// --track-deletes: v1 becomes the last version that holds b.txt, and the
// dataset promises to keep it, so the delete is refused, and v1 is whole.
func TestDelete_ReChecksDropsAfterThePrompt(t *testing.T) {
	const bucket = "delete-recheck-drops"
	if err := createBucket(substrateURL, bucket); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	src := t.TempDir()
	dest := "s3://" + bucket + "/ds"
	want := map[string]string{"a.txt": "cargoship-1891-a\n", "b.txt": "cargoship-1891-b\n", "c.txt": "cargoship-1891-c\n"}
	for name, content := range want {
		writeFile(t, filepath.Join(src, name), content)
	}
	v1 := gcSync(t, src, dest)
	before := gcObjectsOf(t, bucket, "ds", v1)

	out, err := gcRunAtPrompt(t, "Type 'yes' to confirm deletion", "yes", func() {
		if err := os.Remove(filepath.Join(src, "b.txt")); err != nil {
			t.Fatal(err)
		}
		runCargoship(t, "sync", src, dest, "--force", "--region", "us-east-1")
	}, "delete", "--bucket", bucket, "--prefix", "ds", "--upload-id", v1, "--region", "us-east-1")
	if err == nil {
		t.Errorf("delete went ahead although a full version without b.txt landed during the prompt:\n%s", out)
	}
	if after := gcObjectsOf(t, bucket, "ds", v1); len(after) != len(before) {
		t.Fatalf("v1's objects: %d before, %d after the delete; b.txt left the backup\n%s", len(before), len(after), out)
	}
	if !strings.Contains(out, "b.txt") || !strings.Contains(out, "found re-checking just before the delete") {
		t.Errorf("the refusal doesn't name b.txt as found re-checking:\n%s", out)
	}
	gcRestoreAll(t, want, dest+"/uploads/"+v1)
}
