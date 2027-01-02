package cmd

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// TestReplacedTime pins where a fleet cycle takes the time its full version
// records as not_before from (#3053): every manifest it listed, when it
// listed them, which may hold the version stamped since its cache entry was
// written; else the entry; else the version's own time, a lower bound, which
// the note says, and names the version.
func TestReplacedTime(t *testing.T) {
	day := func(s string) time.Time {
		t.Helper()
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	cached := &manifest.Manifest{UploadID: "v2", PreviousManifestID: "v1", CreatedAt: day("2000-01-02T00:00:00Z")}
	stored := *cached
	stored.NotBefore = day("2026-03-12T00:00:00Z") // a prune stamped it since the entry
	v1 := &manifest.Manifest{UploadID: "v1", CreatedAt: day("2026-03-11T00:00:00Z")}

	for _, tc := range []struct {
		name     string
		listed   []*manifest.Manifest
		dataset  string // the full version's; v1, cached's root, when empty
		rec      manifestcache.Recorded
		replaced *manifest.Manifest
		want     string
		note     []string
	}{
		{name: "listed", listed: []*manifest.Manifest{v1, &stored}, replaced: cached, want: "2026-03-12T00:00:00Z"},
		{name: "listed, the line", listed: []*manifest.Manifest{v1, cached}, replaced: cached,
			want: "2026-03-11T00:00:00Z"},
		// The #3089 review, round 7: over the members of its dataset, as a
		// read counts it.
		{name: "listed, a line into another dataset", listed: []*manifest.Manifest{
			{UploadID: "v1", DatasetID: "e", CreatedAt: day("2026-03-11T00:00:00Z")},
			{UploadID: "v2", DatasetID: "d", PreviousManifestID: "v1", CreatedAt: day("2000-01-02T00:00:00Z")}},
			dataset: "d", replaced: cached, want: "2000-01-02T00:00:00Z"},
		{name: "listed, not a version of the dataset", listed: []*manifest.Manifest{v1, &stored}, dataset: "e",
			replaced: cached, want: "0001-01-01T00:00:00Z"},
		// The #3089 review, round 1, finding 1: a version the cycle listed
		// doesn't hold isn't stored, so a read reaches nothing past it, and
		// the full version counts from its own time: it records none.
		{name: "listed, not the version", listed: []*manifest.Manifest{v1}, replaced: cached,
			rec: manifestcache.Recorded{EffectiveAt: day("2099-01-01T00:00:00Z")}, want: "0001-01-01T00:00:00Z"},
		{name: "the entry", rec: manifestcache.Recorded{EffectiveAt: day("2026-03-11T00:00:00Z")}, replaced: cached,
			want: "2026-03-11T00:00:00Z"},
		{name: "the entry, earlier than its own", rec: manifestcache.Recorded{EffectiveAt: day("1999-01-01T00:00:00Z")},
			replaced: cached, want: "2000-01-02T00:00:00Z"},
		{name: "a lower bound", replaced: cached, want: "2000-01-02T00:00:00Z",
			note: []string{"records upload v2's own time, 2000-01-02T00:00:00Z, a lower bound,", "upload v2 continues"}},
		{name: "a version that records no time", replaced: &manifest.Manifest{UploadID: "v2", DatasetID: "d"},
			want: "0001-01-01T00:00:00Z", note: []string{"records no time of upload v2 as the earliest"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataset := tc.dataset
			if dataset == "" {
				dataset = "v1"
			}
			at, note := replacedTime(context.Background(), tc.replaced, dataset, tc.listed, tc.rec)
			assert.Equal(t, tc.want, at.UTC().Format(time.RFC3339))
			if len(tc.note) == 0 {
				assert.Empty(t, note)
			}
			for _, s := range tc.note {
				assert.Contains(t, note, s)
			}
		})
	}
}
