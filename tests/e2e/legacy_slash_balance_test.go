//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// TestLegacySlashedPrefix_BalanceExecute is the #1121 regression. balance
// resolved chunk keys with ResolveObjectKey alone, so for an archive synced to
// "s3://b/p/" before #1012 (chunks at "p//uploads/…") it fetched "p/uploads/…",
// got NoSuchKey, and `balance --execute` failed. It now falls back to the
// slashed key as restore does (#1113), and cleans up the vacated chunk there.
func TestLegacySlashedPrefix_BalanceExecute(t *testing.T) {
	const bucket = "legacy-slashed-balance"
	uploadID, files := legacySlashedArchive(t, bucket, "backups")
	url := "s3://" + bucket + "/backups//uploads/" + uploadID
	ctx := context.Background()
	client := fixtureS3Client()
	legacyChunks := func() []string {
		t.Helper()
		page, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket),
			Prefix: aws.String("backups//uploads/" + uploadID + "/shard-")})
		if err != nil {
			t.Fatalf("list legacy chunks: %v", err)
		}
		var keys []string
		for _, obj := range page.Contents {
			keys = append(keys, aws.ToString(obj.Key))
		}
		return keys
	}
	before := legacyChunks()
	if len(before) == 0 {
		t.Fatal("no legacy chunks to rebalance")
	}

	out, err := runCargoshipAllowErr(t, "balance", url, "--execute", "--region", "us-east-1")
	if err != nil {
		t.Fatalf("balance --execute of a chunked archive synced to a slashed prefix failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Files moved:") {
		t.Fatalf("balance planned no moves, so the test would prove nothing:\n%s", out)
	}
	if left := legacyChunks(); len(left) >= len(before) {
		t.Errorf("balance left every vacated chunk at its slashed key: %d before, %d after (%v)", len(before), len(left), left)
	}

	restoreDir := t.TempDir()
	if out, err := runCargoshipAllowErr(t, "restore", url, restoreDir, "--all", "--region", "us-east-1"); err != nil {
		t.Fatalf("restore after balance failed: %v\n%s", err, out)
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
}
