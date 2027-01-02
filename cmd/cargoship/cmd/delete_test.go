package cmd

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestUploadObjectKeys_DirectUpload guards #487: a direct upload has no
// chunks/shards, so delete must enumerate one object per file — otherwise it
// deletes only the manifest and orphans every file object.
func TestUploadObjectKeys_DirectUpload(t *testing.T) {
	m := &manifest.Manifest{
		Files: []manifest.FileEntry{
			{Path: "a/f1.bin", S3Key: "pfx/a/f1.bin"},
			{Path: "b/f2.bin", S3Key: "pfx/b/f2.bin"},
			// A dedup duplicate references the original's key — must de-dupe.
			{Path: "c/f3.bin", S3Key: "pfx/a/f1.bin", IsDuplicate: true},
		},
		// no Chunks → direct upload
	}
	got := uploadObjectKeys(m, "")
	want := map[string]bool{"pfx/a/f1.bin": true, "pfx/b/f2.bin": true}
	if len(got) != len(want) {
		t.Fatalf("got %d keys %v, want %d unique", len(got), got, len(want))
	}
	for _, k := range got {
		if !want[k] {
			t.Errorf("unexpected key %q", k)
		}
	}
}

// TestUploadObjectKeys_Chunked enumerates chunk object keys for a chunked upload.
func TestUploadObjectKeys_Chunked(t *testing.T) {
	m := &manifest.Manifest{
		Chunks: []manifest.ChunkEntry{
			{ID: 0, ShardID: 0, S3Key: "pfx/uploads/id/shard-0/chunk-0.tar.zst"},
			{ID: 1, ShardID: 1, S3Key: "pfx/uploads/id/shard-1/chunk-1.tar.zst"},
		},
		Files: []manifest.FileEntry{{Path: "x", S3Key: "pfx/uploads/id/shard-0/chunk-0.tar.zst"}},
	}
	got := uploadObjectKeys(m, "")
	if len(got) != 2 {
		t.Fatalf("got %d keys %v, want 2 chunk keys", len(got), got)
	}
}

// TestUploadObjectKeys_ResolvesAgainstPrefix pins #906 for delete: manifest keys
// are relative to the upload prefix. Deleting them raw missed every chunk of an
// upload under a prefix and could delete an unrelated object at the bucket root.
// Direct-upload keys already carry the prefix and must not get it twice.
func TestUploadObjectKeys_ResolvesAgainstPrefix(t *testing.T) {
	chunked := &manifest.Manifest{
		Prefix: "team/data", Bucket: "bkt",
		Chunks: []manifest.ChunkEntry{
			{ID: 0, S3Key: "uploads/id/shard-0/chunk-0.tar.zst"},
			{ID: 1, S3Key: "uploads/id/shard-1/chunk-1.tar.zst"},
		},
	}
	got := uploadObjectKeys(chunked, "team/data")
	want := []string{"team/data/uploads/id/shard-0/chunk-0.tar.zst", "team/data/uploads/id/shard-1/chunk-1.tar.zst"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("chunked keys = %v, want %v", got, want)
	}

	direct := &manifest.Manifest{
		Prefix: "team/data", Bucket: "bkt",
		Files: []manifest.FileEntry{
			{Path: "a", S3Key: "team/data/uploads/id/a"},
			{Path: "b", S3Key: "team/data/uploads/id/a", IsDuplicate: true},
		},
	}
	got = uploadObjectKeys(direct, "team/data")
	if len(got) != 1 || got[0] != "team/data/uploads/id/a" {
		t.Errorf("direct keys = %v, want [team/data/uploads/id/a] (no double prefix, deduplicated)", got)
	}
}

// TestUploadObjectKeys_ResolvesAtTheReadPrefix pins #1023: an upload copied to
// a new prefix records the original's, and its keys must resolve to the copy's
// objects, not the original's, whatever shape they were stored in.
func TestUploadObjectKeys_ResolvesAtTheReadPrefix(t *testing.T) {
	m := &manifest.Manifest{
		Prefix: "staging", Bucket: "bkt",
		Chunks: []manifest.ChunkEntry{{S3Key: "uploads/id/shard-0/chunk-0.tar.zst"}},
	}
	if got := uploadObjectKeys(m, "final"); len(got) != 1 || got[0] != "final/uploads/id/shard-0/chunk-0.tar.zst" {
		t.Errorf("chunked keys of the copy = %v, want [final/uploads/id/shard-0/chunk-0.tar.zst]", got)
	}
	direct := &manifest.Manifest{
		Prefix: "staging", Bucket: "bkt",
		Files: []manifest.FileEntry{{Path: "a", S3Key: "staging/uploads/id/files/a"}},
	}
	if got := uploadObjectKeys(direct, "final/archive"); len(got) != 1 || got[0] != "final/archive/uploads/id/files/a" {
		t.Errorf("direct keys of the copy = %v, want [final/archive/uploads/id/files/a]", got)
	}
}

// TestUploadObjectKeyGroups_OneKey (#3168): since v0.58.0 each object is at
// its one key, under the prefix "uploads" too: a chunk a balance made, where a
// release before #1637 read it at another key, an uploader's chunk, and a
// direct upload's file.
func TestUploadObjectKeyGroups_OneKey(t *testing.T) {
	const rebalanced = "uploads/id/shard-0/chunk-rebalance-0.tar.zst"
	chunked := &manifest.Manifest{Prefix: "uploads", Bucket: "b", Chunks: []manifest.ChunkEntry{{S3Key: rebalanced}}}
	assert.Equal(t, [][]string{{"uploads/" + rebalanced}}, uploadObjectKeyGroups(chunked, "uploads"),
		"a balanced chunk has no prior key")

	const chunk = "uploads/id/shard-0/chunk-0.tar.zst"
	chunked = &manifest.Manifest{Prefix: "uploads", Bucket: "b", Chunks: []manifest.ChunkEntry{{S3Key: chunk}}}
	assert.Equal(t, [][]string{{"uploads/" + chunk}}, uploadObjectKeyGroups(chunked, "uploads"),
		"an uploader's chunk has no prior key")

	const file = "uploads/uploads/d/files/shard-0/chunk-7.bin"
	direct := &manifest.Manifest{Version: manifest.ManifestVersion, Prefix: "uploads", Bucket: "b",
		Files: []manifest.FileEntry{{S3Key: file}}}
	assert.Equal(t, [][]string{{file}}, uploadObjectKeyGroups(direct, "uploads"),
		"a direct upload's files have no prior key")
}

func TestUnreadableSummary(t *testing.T) {
	var u []unreadableManifest
	for i := 0; i < 7; i++ {
		u = append(u, unreadableManifest{UploadID: fmt.Sprintf("u%d", i), Err: errors.New("AccessDenied")})
	}
	got := unreadableSummaryFor(nil, u)
	if !strings.Contains(got, "u0 (AccessDenied)") || !strings.Contains(got, "and 2 more") || strings.Contains(got, "u6") {
		t.Errorf("summary = %q, want five named and the rest counted", got)
	}
}
