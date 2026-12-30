package cmd

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
		rec      manifestcache.Recorded
		replaced *manifest.Manifest
		want     string
		note     []string
	}{
		{name: "listed", listed: []*manifest.Manifest{v1, &stored}, replaced: cached, want: "2026-03-12T00:00:00Z"},
		{name: "listed, the line", listed: []*manifest.Manifest{v1, cached}, replaced: cached,
			want: "2026-03-11T00:00:00Z"},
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
		{name: "an entry at an older schema", replaced: &manifest.Manifest{UploadID: "v2", DatasetID: "d"},
			want: "0001-01-01T00:00:00Z", note: []string{"records no time of upload v2 as the earliest"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at, note := replacedTime(tc.replaced, tc.listed, tc.rec)
			assert.Equal(t, tc.want, at.UTC().Format(time.RFC3339))
			if len(tc.note) == 0 {
				assert.Empty(t, note)
			}
			for _, s := range tc.note {
				assert.Contains(t, note, s)
			}
		})
	}

	w := lineTimeWarning("v2", day("2000-01-02T00:00:00Z"), errors.New("read upload v1: access denied"))
	assert.Contains(t, w, "This full version records 2000-01-02T00:00:00Z as the earliest time a read by date "+
		"(--as-of) counts it from, a lower bound")
	assert.Contains(t, w, "upload v2 and the versions it continues")
	assert.Contains(t, w, "(read upload v1: access denied)")
}

// TestStoredLineTime pins the #3089 review, round 1, finding 2: upload
// --incremental's full version takes the time from the version as it is
// stored, not from --prev-manifest's copy; none when it isn't stored; and
// refuses when it can't be read for another reason.
func TestStoredLineTime(t *testing.T) {
	day := func(s string) time.Time {
		t.Helper()
		v, err := time.Parse(time.RFC3339, s)
		require.NoError(t, err)
		return v
	}
	v0 := &manifest.Manifest{UploadID: "v0", CreatedAt: day("2099-02-01T00:00:00Z")}
	v1 := &manifest.Manifest{UploadID: "v1", ReplacesManifestID: "v0", CreatedAt: day("2000-01-02T00:00:00Z"),
		NotBefore: day("2099-03-01T00:00:00Z")} // a prune stamped it since the file was taken
	denied := errors.New("access denied")
	store := func(held map[string]*manifest.Manifest, failing map[string]error) manifest.ChainFetcher {
		return func(_ context.Context, id string) (*manifest.Manifest, error) {
			if err := failing[id]; err != nil {
				return nil, err
			}
			if m := held[id]; m != nil {
				return m, nil
			}
			return nil, &types.NoSuchKey{}
		}
	}
	for _, tc := range []struct {
		name    string
		store   manifest.ChainFetcher
		want    string
		warning []string
		err     string
	}{
		{name: "as stored", store: store(map[string]*manifest.Manifest{"v1": v1}, nil), want: "2099-03-01T00:00:00Z"},
		{name: "the line", store: store(map[string]*manifest.Manifest{"v1": {UploadID: "v1", ReplacesManifestID: "v0",
			CreatedAt: day("2000-01-02T00:00:00Z")}, "v0": v0}, nil), want: "2099-02-01T00:00:00Z"},
		{name: "not stored", store: store(nil, nil), want: "0001-01-01T00:00:00Z"},
		{name: "unreadable", store: store(nil, map[string]error{"v1": denied}), want: "0001-01-01T00:00:00Z",
			err: "can't be read: read its stored manifest: access denied"},
		{name: "the line unreadable", store: store(map[string]*manifest.Manifest{"v1": v1},
			map[string]error{"v0": denied}), want: "2099-03-01T00:00:00Z",
			warning: []string{"records 2099-03-01T00:00:00Z as the earliest time", "a lower bound", "upload v1 and",
				"access denied"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var w bytes.Buffer
			at, err := storedLineTime(context.Background(), &w, tc.store, "/data", "v1")
			assert.Equal(t, tc.want, at.UTC().Format(time.RFC3339))
			if tc.err != "" {
				require.Error(t, err)
				assert.ErrorIs(t, err, denied)
				assert.Contains(t, err.Error(), "refusing to upload a full version of /data in place of upload v1")
				assert.Contains(t, err.Error(), tc.err)
				assert.Empty(t, w.String())
				return
			}
			require.NoError(t, err)
			if len(tc.warning) == 0 {
				assert.Empty(t, w.String())
			}
			for _, s := range tc.warning {
				assert.Contains(t, w.String(), s)
			}
		})
	}
}
