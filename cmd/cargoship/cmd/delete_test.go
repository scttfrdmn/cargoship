package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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

// TestUploadObjectKeyGroups_PriorKeys (#1637): under the prefix "uploads" a
// chunk a balance before #1637 made may be where the resolution of that time
// named it, so delete looks there too, and deletes it there only when the
// object is not at its other keys. No other object has that key.
func TestUploadObjectKeyGroups_PriorKeys(t *testing.T) {
	const rebalanced = "uploads/id/shard-0/chunk-rebalance-0.tar.zst"
	chunked := &manifest.Manifest{Prefix: "uploads", Bucket: "b", Chunks: []manifest.ChunkEntry{{S3Key: rebalanced}}}
	assert.Equal(t, [][]string{{"uploads/" + rebalanced, "uploads//" + rebalanced, rebalanced}}, uploadObjectKeyGroups(chunked, "uploads"))
	assert.Equal(t, map[string][]string{rebalanced: {"uploads/" + rebalanced, "uploads//" + rebalanced}}, uploadPriorKeys(chunked, "uploads"))

	const chunk = "uploads/id/shard-0/chunk-0.tar.zst"
	chunked = &manifest.Manifest{Prefix: "uploads", Bucket: "b", Chunks: []manifest.ChunkEntry{{S3Key: chunk}}}
	assert.Equal(t, [][]string{{"uploads/" + chunk, "uploads//" + chunk}}, uploadObjectKeyGroups(chunked, "uploads"),
		"an uploader's chunk has no prior key")
	assert.Empty(t, uploadPriorKeys(chunked, "uploads"))

	const shaped = "uploads/d/shard-0/chunk-7.bin"
	direct := &manifest.Manifest{Version: "2.1", Prefix: "uploads", Bucket: "b", Files: []manifest.FileEntry{{S3Key: shaped}}}
	assert.Equal(t, [][]string{{shaped}}, uploadObjectKeyGroups(direct, "uploads"),
		"a direct upload before v0.31.0 recorded the full key, and has no other")
	direct.Version = manifest.ManifestVersion
	assert.Equal(t, [][]string{{"uploads/" + shaped}}, uploadObjectKeyGroups(direct, "uploads"),
		"a direct upload has no pre-#1012 twin, and its files no prior key")
}

// TestChunkRootOf: a chunk key's root is what precedes "shard-<n>/chunk-…".
func TestChunkRootOf(t *testing.T) {
	tests := []struct {
		key, root string
		ok        bool
	}{
		{"p/u1/shard-0/chunk-0.tar.zst", "p/u1/", true},
		{"u2/shard-12/chunk-rebalance-3.tar", "u2/", true},
		{"shard-0/chunk-0.tar.zst", "", false},
		{"p/u1/shard-x/chunk-0.tar.zst", "", false},
		{"p/u1/shard-0/data.bin", "", false},
		{"p/u1/files/a.txt", "", false},
		{"p/u1/shard-0/chunk-0/x", "", false},
	}
	for _, tt := range tests {
		root, ok := chunkRootOf(tt.key)
		assert.Equal(t, tt.ok, ok, tt.key)
		assert.Equal(t, tt.root, root, tt.key)
	}
}

// TestDeletablePriors: a prior key is kept off the delete list when the
// object is at the key it is the prior of, or when it is in the root of an
// upload whose manifest is stored there (#1637). Each root is listed once.
func TestDeletablePriors(t *testing.T) {
	f := &fakeLister{pageSize: 1000, objects: map[string]int64{
		"uploads/copied/manifest.json.gz":          1, // the same upload, copied to the bucket root
		"uploads/copied/shard-0/chunk-0.tar":       1,
		"uploads/copied/shard-0/chunk-1.tar":       1,
		"uploads/vacant/shard-0/chunk-0.tar":       1, // a chunk a balance before #1637 wrote
		"uploads/partial/manifest.partial.json.gz": 1,
		"uploads/partial/shard-0/chunk-0.tar":      1,
	}}
	priors := map[string][]string{
		"uploads/copied/shard-0/chunk-0.tar":  {"uploads/uploads/copied/shard-0/chunk-0.tar"},
		"uploads/copied/shard-0/chunk-1.tar":  {"uploads/uploads/copied/shard-0/chunk-1.tar"},
		"uploads/vacant/shard-0/chunk-0.tar":  {"uploads/uploads/vacant/shard-0/chunk-0.tar"},
		"uploads/shadow/shard-0/chunk-0.tar":  {"uploads/uploads/shadow/shard-0/chunk-0.tar"},
		"uploads/partial/shard-0/chunk-0.tar": {"uploads/uploads/partial/shard-0/chunk-0.tar"},
	}
	present := existingSet{"uploads/uploads/shadow/shard-0/chunk-0.tar": 1}
	keys := []string{"a", "uploads/copied/shard-0/chunk-0.tar", "uploads/copied/shard-0/chunk-1.tar",
		"uploads/vacant/shard-0/chunk-0.tar", "uploads/shadow/shard-0/chunk-0.tar", "uploads/partial/shard-0/chunk-0.tar"}

	deletable, kept, err := deletablePriors(context.Background(), manifest.NewStoredUploads(f, "b"), keys, priors, nil, present)
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "uploads/vacant/shard-0/chunk-0.tar"}, deletable)
	assert.Equal(t, []string{"uploads/copied/shard-0/chunk-0.tar", "uploads/copied/shard-0/chunk-1.tar",
		"uploads/shadow/shard-0/chunk-0.tar", "uploads/partial/shard-0/chunk-0.tar"}, kept)
	assert.Equal(t, 1, strings.Count(strings.Join(f.prefixes, " "), "uploads/copied/manifest."), "a root is listed once: %v", f.prefixes)

	f.err = errors.New("AccessDenied")
	_, _, err = deletablePriors(context.Background(), manifest.NewStoredUploads(f, "b"), keys, priors, nil, existingSet{})
	assert.ErrorContains(t, err, "AccessDenied", "a root that can't be listed deletes nothing")
}

// TestDeletablePriors_AFileNamedLikeAManifest pins #2169 at delete and prune.
// A direct upload before v0.52.0 under x//y stored its files under the
// prefix cleaned, at x/y/uploads/V/files/…, keys with no other (#2088 review
// H1), so each is kept only when an upload root it is in holds a manifest.
// One of its files, src/vendor/uploads/v1/manifest.txt, made the root
// …/files/src/vendor/uploads/v1/ hold one, so delete kept it and the files
// beside it, billed and named by nothing once the manifest was deleted.
// Only a manifest object makes a root another upload's now, so they are
// deleted with the upload. Those in a root that holds a manifest are still
// kept.
func TestDeletablePriors_AFileNamedLikeAManifest(t *testing.T) {
	const named, held = "x/y/uploads/V/files/src/vendor/uploads/v1/", "x/y/uploads/V/files/lib/uploads/v2/"
	f := &fakeLister{pageSize: 1, objects: map[string]int64{
		named + "manifest.txt": 1, named + "lib.go": 1,
		held + "manifest.txt": 1, held + "lib.go": 1, held + manifest.ManifestFileNameGZ: 1, // another upload's
	}}
	keys := []string{named + "lib.go", named + "manifest.txt", held + "lib.go", held + "manifest.txt"}
	priors := map[string][]string{}
	for _, k := range keys {
		priors[k] = nil // a file's key under the prefix cleaned has no other
	}
	deletable, kept, err := deletablePriors(context.Background(), manifest.NewStoredUploads(f, "b"), keys, priors, nil, existingSet{})
	require.NoError(t, err)
	assert.Equal(t, []string{named + "lib.go", named + "manifest.txt"}, deletable, "a file named manifest.txt is no manifest")
	assert.Equal(t, []string{held + "lib.go", held + "manifest.txt"}, kept, "a root that holds a manifest is another upload's")
}

// TestDeletablePriors_LegacyTwin: a chunk of an archive a sync before #1012
// wrote under "uploads/" is at its pre-#1012 twin, "uploads//uploads/<id>/…",
// and not at its key. The object at its prior key is then another one, and is
// kept, as when the chunk is at its key (#1637).
func TestDeletablePriors_LegacyTwin(t *testing.T) {
	const rel = "uploads/20261205-0123456789abcdef/shard-0/chunk-rebalance-1.tar.zst"
	m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "20261205-0123456789abcdef", Bucket: "b",
		Prefix: "uploads/", TotalChunks: 1, Chunks: []manifest.ChunkEntry{{ID: 1, S3Key: rel}},
		Files: []manifest.FileEntry{{Path: "a.txt", S3Key: rel}}}
	key, twin, prior := "uploads/"+rel, "uploads//"+rel, rel
	require.Equal(t, [][]string{{key, twin, prior}}, uploadObjectKeyGroups(m, m.Prefix))
	present := existingSet{twin: 1, prior: 1}
	f := &fakeLister{pageSize: 1000, objects: map[string]int64{twin: 1, prior: 1}}

	deletable, kept, err := deletablePriors(context.Background(), manifest.NewStoredUploads(f, "b"),
		[]string{twin, prior}, uploadPriorKeys(m, m.Prefix), nil, present)
	require.NoError(t, err)
	assert.Equal(t, []string{twin}, deletable)
	assert.Equal(t, []string{prior}, kept)
}

// TestPrintKeptPriors: the objects kept at an earlier release's keys are
// named, ten at most.
func TestPrintKeptPriors(t *testing.T) {
	var b strings.Builder
	printKeptPriors(&b, nil)
	assert.Empty(t, b.String())
	var kept []string
	for i := range 12 {
		kept = append(kept, fmt.Sprintf("uploads/u/shard-0/chunk-%d.tar", i))
	}
	printKeptPriors(&b, kept)
	assert.Contains(t, b.String(), "12 object(s)")
	assert.Contains(t, b.String(), "chunk-9.tar")
	assert.NotContains(t, b.String(), "chunk-10.tar")
	assert.Contains(t, b.String(), "... and 2 more")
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
