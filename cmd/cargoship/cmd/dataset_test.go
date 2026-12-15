package cmd

import (
	"context"
	"errors"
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

// TestCheckUnreadableSelection pins the rule of #1428: with a manifest under
// the prefix that can't be read, the newest version (HEAD, or the newest by a
// date) is refused, naming it; a version named by its ordinal that was read
// goes ahead with a warning; one that wasn't found says it may be unreadable.
func TestCheckUnreadableSelection(t *testing.T) {
	bad := []unreadableManifest{{UploadID: "u4", Err: errors.New("corrupt")}}
	v1 := &manifest.Manifest{UploadID: "u1", VersionOrdinal: 1}
	notFound := errors.New(`dataset "ds" has no version 4`)
	for _, tc := range []struct {
		name       string
		unreadable []unreadableManifest
		version    int
		sel        *manifest.Manifest
		selErr     error
		wantErr    string
		wantWarn   bool
	}{
		{"nothing unreadable", nil, 0, v1, nil, "", false},
		{"nothing unreadable, not found", nil, 4, nil, notFound, "no version 4", false},
		{"HEAD", bad, 0, v1, nil, "could be its newest version (u4 (corrupt))", false},
		{"named and read", bad, 1, v1, nil, "", true},
		{"named, not found", bad, 4, nil, notFound, "it may be one of them (u4 (corrupt))", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var w strings.Builder
			got, err := checkUnreadableSelection(&w, tc.unreadable, "ds", tc.version > 0, "with --version", tc.sel, tc.selErr)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tc.wantErr)
				}
				if got != nil {
					t.Errorf("a refused selection returned %v", got)
				}
			} else if err != nil || got != tc.sel {
				t.Fatalf("got %v, %v; want %v", got, err, tc.sel)
			}
			if warned := strings.Contains(w.String(), "u4"); warned != tc.wantWarn {
				t.Errorf("warning %q, want one: %v", w.String(), tc.wantWarn)
			}
		})
	}
}

func TestSelectorUploadID(t *testing.T) {
	for sel, want := range map[string]string{"20261214-0123456789abcdef": "20261214-0123456789abcdef", " abc ": "abc",
		"": "", "head": "", "HEAD": "", "2": "", "v2": "", "2026-01-02": ""} {
		got, ok := selectorUploadID(sel)
		if got != want || ok != (want != "") {
			t.Errorf("selectorUploadID(%q) = %q, %v; want %q", sel, got, ok, want)
		}
	}
}

func TestSelectorOrdinal(t *testing.T) {
	for sel, want := range map[string]int{"2": 2, "v3": 3, " v1 ": 1, "": 0, "head": 0, "HEAD": 0, "2026-01-02": 0, "0": 0, "-1": 0, "x": 0} {
		if got := selectorOrdinal(sel); got != want {
			t.Errorf("selectorOrdinal(%q) = %d, want %d", sel, got, want)
		}
	}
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
		m, err := resolveSelector(ctx, all, nil, "ds", sel, time.UTC)
		if err != nil || m.UploadID != want {
			t.Errorf("selector %q: got %v err %v, want %s", sel, m, err, want)
		}
	}
	if _, err := resolveSelector(ctx, all, nil, "ds", "garbage", time.UTC); err == nil {
		t.Error("garbage selector should error")
	}
}

// TestResolveSelector_DateIsLocal pins #1433: dataset diff --from/--to
// YYYY-MM-DD read the date as a UTC day, while restore --as-of reads it as a
// local one (#1043). West of UTC, a version made on the evening of the 3rd,
// local time, is already the 4th in UTC, so "2026-12-03" missed it.
func TestResolveSelector_DateIsLocal(t *testing.T) {
	west := time.FixedZone("UTC-8", -8*3600)
	all := []*manifest.Manifest{
		{UploadID: "morning", DatasetID: "ds", VersionOrdinal: 1, CreatedAt: time.Date(2026, 12, 3, 9, 0, 0, 0, west)},
		{UploadID: "evening", DatasetID: "ds", VersionOrdinal: 2, CreatedAt: time.Date(2026, 12, 3, 21, 0, 0, 0, west)},
		{UploadID: "next-day", DatasetID: "ds", VersionOrdinal: 3, CreatedAt: time.Date(2026, 12, 4, 9, 0, 0, 0, west)},
	}
	m, err := resolveSelector(context.Background(), all, nil, "ds", "2026-12-03", west)
	if err != nil {
		t.Fatal(err)
	}
	if m.UploadID != "evening" {
		t.Errorf("2026-12-03 in UTC-8 resolved to %s, want evening (the last version made on the 3rd, local time)", m.UploadID)
	}
}

// TestPrunedManifestKeys pins #1021: a pruned version's manifest keys are
// deleted unless a kept version references the same key, as a pre-#1020 direct
// upload's root-level manifest.json does. #2004: its partial manifests too,
// before the final ones, which a resume that couldn't delete them left.
func TestPrunedManifestKeys(t *testing.T) {
	plan := &manifest.PrunePlan{
		Prune:          []*manifest.Manifest{{UploadID: "u2"}, {UploadID: "u1"}},
		KeepObjectKeys: map[string]bool{"ds/uploads/u1/manifest.json": true, "ds/uploads/u3/files/a": true},
	}
	got := prunedManifestKeys("ds", plan)
	want := slices.Concat(manifest.PartialManifestObjectKeys("ds", "u2"), manifest.ManifestObjectKeys("ds", "u2"),
		manifest.PartialManifestObjectKeys("ds", "u1"), manifest.ManifestObjectKeys("ds", "u1"))
	if !slices.Contains(want, "ds/uploads/u2/"+manifest.PartialManifestFileNameGZ) {
		t.Fatalf("PartialManifestObjectKeys names no partial manifest: %v", want)
	}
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

// TestPruneDeletionKeys_PriorKeys (#1637): under the prefix "uploads" a pruned
// version's chunk that a balance before #1637 made may be where the
// resolution of that time named it, so prune deletes that key too, unless a
// kept version may read it there. No other chunk has that key.
func TestPruneDeletionKeys_PriorKeys(t *testing.T) {
	plan := &manifest.PrunePlan{
		Prune: []*manifest.Manifest{{UploadID: "u1", Prefix: "uploads", Bucket: "b", Chunks: []manifest.ChunkEntry{
			{S3Key: "uploads/u1/shard-0/chunk-rebalance-0.tar.zst"}, {S3Key: "uploads/u1/shard-0/chunk-rebalance-1.tar.zst"},
			{S3Key: "uploads/u1/shard-0/chunk-2.tar.zst"},
		}}},
		KeepObjectKeys: map[string]bool{"uploads/u1/shard-0/chunk-rebalance-1.tar.zst": true},
	}
	got := pruneDeletionKeys("uploads", plan)
	if !slices.Contains(got, "uploads/u1/shard-0/chunk-rebalance-0.tar.zst") {
		t.Errorf("the prior key of a pruned chunk is not deleted: %v", got)
	}
	if slices.Contains(got, "uploads/u1/shard-0/chunk-2.tar.zst") {
		t.Errorf("an uploader's chunk has no prior key to delete: %v", got)
	}
	if slices.Contains(got, "uploads/u1/shard-0/chunk-rebalance-1.tar.zst") {
		t.Errorf("a prior key a kept version may read is deleted: %v", got)
	}
	seen := map[string]bool{}
	for _, k := range got {
		if seen[k] {
			t.Errorf("%s is listed twice: %v", k, got)
		}
		seen[k] = true
	}
}
