package cmd

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

func day(s string) time.Time {
	t, _ := time.Parse("2006-01-02", s)
	return t
}

// three versions of dataset "ds" plus an unrelated dataset.
func versionFixtures() []*manifest.Manifest {
	return []*manifest.Manifest{
		{UploadID: "u1", DatasetID: "ds", VersionOrdinal: 1, CreatedAt: day("2026-06-01")},
		{UploadID: "u2", DatasetID: "ds", VersionOrdinal: 2, CreatedAt: day("2026-07-01")},
		{UploadID: "u3", DatasetID: "ds", VersionOrdinal: 3, CreatedAt: day("2026-08-01")},
		{UploadID: "x1", DatasetID: "other", VersionOrdinal: 1, CreatedAt: day("2026-06-15")},
	}
}

func TestSelectDatasetVersion(t *testing.T) {
	all := versionFixtures()
	ctx := context.Background()

	// Exact ordinal.
	if m, err := selectDatasetVersion(ctx, all, nil, "ds", 2, time.Time{}); err != nil || m.UploadID != "u2" {
		t.Errorf("version 2: got %v err %v, want u2", m, err)
	}
	// HEAD (version 0, no asOf) → highest ordinal.
	if m, err := selectDatasetVersion(ctx, all, nil, "ds", 0, time.Time{}); err != nil || m.UploadID != "u3" {
		t.Errorf("HEAD: got %v err %v, want u3", m, err)
	}
	// as-of: newest at or before 2026-07-15 → u2.
	if m, err := selectDatasetVersion(ctx, all, nil, "ds", 0, day("2026-07-15")); err != nil || m.UploadID != "u2" {
		t.Errorf("as-of 07-15: got %v err %v, want u2", m, err)
	}
	// Unknown version and unknown dataset are errors.
	if _, err := selectDatasetVersion(ctx, all, nil, "ds", 9, time.Time{}); err == nil {
		t.Error("version 9 should error")
	}
	if _, err := selectDatasetVersion(ctx, all, nil, "nope", 0, time.Time{}); err == nil {
		t.Error("unknown dataset should error")
	}
	// as-of before any version → error.
	if _, err := selectDatasetVersion(ctx, all, nil, "ds", 0, day("2026-01-01")); err == nil {
		t.Error("as-of before all versions should error")
	}
}

func TestResolveSelector(t *testing.T) {
	all := versionFixtures()
	ctx := context.Background()

	cases := map[string]string{"": "u3", "head": "u3", "HEAD": "u3", "2": "u2", "v2": "u2", "2026-07-15": "u2"}
	for sel, want := range cases {
		m, err := resolveSelector(ctx, all, nil, "ds", sel)
		if err != nil || m.UploadID != want {
			t.Errorf("selector %q: got %v err %v, want %s", sel, m, err, want)
		}
	}
	if _, err := resolveSelector(ctx, all, nil, "ds", "garbage"); err == nil {
		t.Error("garbage selector should error")
	}
}

// TestPrunedManifestKeys pins #1021: a pruned version's manifest keys are
// deleted unless a kept version references the same key, as a pre-#1020 direct
// upload's root-level manifest.json does.
func TestPrunedManifestKeys(t *testing.T) {
	plan := &manifest.PrunePlan{
		Prune:          []*manifest.Manifest{{UploadID: "u2"}, {UploadID: "u1"}},
		KeepObjectKeys: map[string]bool{"ds/uploads/u1/manifest.json": true, "ds/uploads/u3/files/a": true},
	}
	got := prunedManifestKeys("ds", plan)
	want := append(manifest.ManifestObjectKeys("ds", "u2"), manifest.ManifestObjectKeys("ds", "u1")...)
	// The kept file, and its legacy twin, which stores that map keys onto a
	// filesystem treat as the same object.
	want = slices.DeleteFunc(want, func(k string) bool { return k == "ds/uploads/u1/manifest.json" || k == "ds//uploads/u1/manifest.json" })
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("prunedManifestKeys = %v, want %v (u1's manifest.json is a kept version's file)", got, want)
	}

	// #1012: at a bucket root the keys are uploads/<id>/… and the legacy
	// /uploads/<id>/…, never only the legacy one.
	root := prunedManifestKeys("", &manifest.PrunePlan{Prune: []*manifest.Manifest{{UploadID: "u1"}}, KeepObjectKeys: map[string]bool{}})
	if !slices.Contains(root, "uploads/u1/manifest.json.gz") || !slices.Contains(root, "/uploads/u1/manifest.json.gz") {
		t.Errorf("bucket-root prunedManifestKeys = %v, want both the normalized and the legacy manifest key", root)
	}
}

// TestIsFinalManifestName: the listing counts final manifests only.
func TestIsFinalManifestName(t *testing.T) {
	for name, want := range map[string]bool{
		"manifest.json.gz": true, "manifest.json": true, "manifest.encrypted.json.gz": true, "manifest.encrypted.json": true,
		"manifest.partial.json.gz": false, "files/manifest.json": false, "shard-0/chunk-0.tar.zst": false,
	} {
		if got := isFinalManifestName(name); got != want {
			t.Errorf("isFinalManifestName(%q) = %v, want %v", name, got, want)
		}
	}
}

// TestPruneDeletionKeys_LegacySlashedChunks is the prune half of #1117: a
// version a pre-#1012 sync stored under "ds//uploads/…" has its chunks there, so
// prune must delete that form too or leave them behind, unreferenced and billed.
// A twin whose key a kept version needs is never deleted.
func TestPruneDeletionKeys_LegacySlashedChunks(t *testing.T) {
	plan := &manifest.PrunePlan{
		Prune: []*manifest.Manifest{{UploadID: "u1", Prefix: "ds", Chunks: []manifest.ChunkEntry{
			{S3Key: "uploads/u1/shard-0/chunk-0.tar.zst"}, {S3Key: "uploads/u1/shard-0/chunk-1.tar.zst"},
		}}},
		KeepObjectKeys: map[string]bool{"ds//uploads/u1/shard-0/chunk-1.tar.zst": true},
	}
	got := pruneDeletionKeys("ds", plan)
	if !slices.Contains(got, "ds/uploads/u1/shard-0/chunk-0.tar.zst") {
		t.Errorf("the normalized chunk key is missing: %v", got)
	}
	if !slices.Contains(got, "ds//uploads/u1/shard-0/chunk-0.tar.zst") {
		t.Errorf("the legacy p//uploads chunk key is not deleted (#1117): %v", got)
	}
	if slices.Contains(got, "ds//uploads/u1/shard-0/chunk-1.tar.zst") {
		t.Errorf("a legacy key a kept version needs is deleted: %v", got)
	}
	if root := pruneDeletionKeys("", &manifest.PrunePlan{Prune: plan.Prune, KeepObjectKeys: map[string]bool{}}); slices.ContainsFunc(root, func(k string) bool { return strings.HasPrefix(k, "/") && strings.Contains(k, "shard-") }) {
		t.Errorf("a bucket-root prune invented a legacy chunk key: %v", root)
	}
}
