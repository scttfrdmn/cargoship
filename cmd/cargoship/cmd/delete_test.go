package cmd

import (
	"errors"
	"fmt"
	"strings"
	"testing"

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
	// Each chunk at its key and at the legacy "p//uploads" form a pre-#1012
	// slashed-prefix sync stored it under (#1117).
	want := []string{
		"team/data/uploads/id/shard-0/chunk-0.tar.zst", "team/data//uploads/id/shard-0/chunk-0.tar.zst",
		"team/data/uploads/id/shard-1/chunk-1.tar.zst", "team/data//uploads/id/shard-1/chunk-1.tar.zst",
	}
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
	if got := uploadObjectKeys(m, "final"); len(got) != 2 || got[0] != "final/uploads/id/shard-0/chunk-0.tar.zst" || got[1] != "final//uploads/id/shard-0/chunk-0.tar.zst" {
		t.Errorf("chunked keys of the copy = %v, want the copy's key and its legacy slashed form (#1117)", got)
	}
	direct := &manifest.Manifest{
		Prefix: "staging", Bucket: "bkt",
		Files: []manifest.FileEntry{{Path: "a", S3Key: "staging/uploads/id/files/a"}},
	}
	if got := uploadObjectKeys(direct, "final/archive"); len(got) != 1 || got[0] != "final/archive/uploads/id/files/a" {
		t.Errorf("direct keys of the copy = %v, want [final/archive/uploads/id/files/a]", got)
	}
}

// TestUploadObjectKeyGroups_PriorKeys (#1637): under the prefix "uploads" an
// object may be where the resolution before #1637 named it, so delete looks
// there too, and deletes it there only when the object is not at its key.
func TestUploadObjectKeyGroups_PriorKeys(t *testing.T) {
	const chunk = "uploads/id/shard-0/chunk-0.tar.zst"
	chunked := &manifest.Manifest{Prefix: "uploads", Bucket: "b", Chunks: []manifest.ChunkEntry{{S3Key: chunk}}}
	got := uploadObjectKeyGroups(chunked, "uploads")
	want := [][]string{{"uploads/" + chunk, "uploads//" + chunk, chunk}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("chunk groups = %v, want %v", got, want)
	}
	priors := uploadPriorKeys(chunked, "uploads")
	if len(priors) != 1 || priors[chunk] != "uploads/"+chunk {
		t.Errorf("prior keys = %v, want %s -> uploads/%s", priors, chunk, chunk)
	}

	direct := &manifest.Manifest{Prefix: "uploads", Bucket: "b", Files: []manifest.FileEntry{{S3Key: "uploads/d/shard-0/chunk-7.bin"}}}
	got = uploadObjectKeyGroups(direct, "uploads")
	want = [][]string{{"uploads/uploads/d/shard-0/chunk-7.bin", "uploads/d/shard-0/chunk-7.bin"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("direct groups = %v, want %v (a direct upload has no pre-#1012 twin)", got, want)
	}
}

// TestWithoutShadowedPriors: a prior key is kept off the delete list when the
// object is at the key it is the prior of (#1637).
func TestWithoutShadowedPriors(t *testing.T) {
	priors := map[string]string{"prior-a": "a", "prior-b": "b"}
	present := existingSet{"a": 1, "prior-a": 1, "prior-b": 1}
	got := withoutShadowedPriors([]string{"a", "prior-a", "prior-b", "c"}, priors, present)
	if fmt.Sprint(got) != fmt.Sprint([]string{"a", "prior-b", "c"}) {
		t.Errorf("withoutShadowedPriors = %v, want [a prior-b c]", got)
	}
}

func TestUnreadableSummary(t *testing.T) {
	var u []unreadableManifest
	for i := 0; i < 7; i++ {
		u = append(u, unreadableManifest{UploadID: fmt.Sprintf("u%d", i), Err: errors.New("AccessDenied")})
	}
	got := unreadableSummary(u)
	if !strings.Contains(got, "u0 (AccessDenied)") || !strings.Contains(got, "and 2 more") || strings.Contains(got, "u6") {
		t.Errorf("summary = %q, want five named and the rest counted", got)
	}
}
