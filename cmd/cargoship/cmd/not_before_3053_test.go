package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aws/smithy-go"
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

// TestListedReplacedTime pins the #3089 review, round 6: the time a full
// version records in place of upload v1 is the one a read by date counts
// v1 from, over the listing, read as the read reads it, by EffectiveTimes,
// and never one from --prev-manifest's file. A listing that fails, or a
// manifest it lists that can't be read, records none, with a warning that
// names what records it. A downgrade on v1's line, an unclaimed seal, or a
// plaintext v1 where the file records an encrypted one is refused.
func TestListedReplacedTime(t *testing.T) {
	day := func(s string) time.Time {
		t.Helper()
		v, err := time.Parse(time.RFC3339, s)
		require.NoError(t, err)
		return v
	}
	sealed := func(m manifest.Manifest) *manifest.Manifest {
		m.Encryption = &manifest.EncryptionMetadata{ManifestEncrypted: true}
		return &m
	}
	// Versions of one dataset, as a full version records its dataset.
	v0 := &manifest.Manifest{UploadID: "v0", DatasetID: "d", CreatedAt: day("2099-02-01T00:00:00Z")}
	v1 := &manifest.Manifest{UploadID: "v1", DatasetID: "d", ReplacesManifestID: "v0",
		CreatedAt: day("2000-01-02T00:00:00Z")}
	stamped := *v1
	stamped.NotBefore = day("2099-03-01T00:00:00Z") // a prune stamped it since the file was taken
	// The file records a later time than the store does: nothing vouches for it.
	local := &manifest.Manifest{UploadID: "v1", DatasetID: "d", ReplacesManifestID: "v0",
		CreatedAt: day("2099-12-31T00:00:00Z")}
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	broken := errors.New("manifest s3://b/p/uploads/v1/manifest.json.gz exists but could not be parsed")
	downgrade := fmt.Errorf("%w: s3://b/p/uploads/v0/manifest.json.gz is plaintext but records manifest_encrypted: "+
		"true", manifest.ErrManifestDowngrade)
	type listing struct {
		all        []*manifest.Manifest
		unreadable []unreadableManifest
		sources    map[string]manifest.ManifestSource
		err        error
	}
	for _, tc := range []struct {
		name    string
		local   *manifest.Manifest
		dataset string // the full version's; d, v1's, when empty
		list    listing
		want    string
		warning []string
		absent  []string
		refused error
	}{
		{name: "as a read counts it", list: listing{all: []*manifest.Manifest{v0, v1}}, want: "2099-02-01T00:00:00Z"},
		// The #3089 review, round 7: a read counts v1 over its dataset's
		// members only (selectDatasetVersion), which leave out a link of
		// another dataset, and a legacy one whose root is gone.
		{name: "a link of another dataset", list: listing{all: []*manifest.Manifest{
			{UploadID: "v0", DatasetID: "e", CreatedAt: day("2099-02-01T00:00:00Z")},
			{UploadID: "v1", DatasetID: "d", ReplacesManifestID: "v0", CreatedAt: day("2000-01-02T00:00:00Z")}}},
			want: "2000-01-02T00:00:00Z"},
		{name: "a legacy link whose root is gone", list: listing{all: []*manifest.Manifest{
			{UploadID: "v0", PreviousManifestID: "gone", CreatedAt: day("2099-02-01T00:00:00Z")},
			{UploadID: "v1", DatasetID: "d", ReplacesManifestID: "v0", CreatedAt: day("2000-01-02T00:00:00Z")}}},
			want: "2000-01-02T00:00:00Z"},
		{name: "a legacy link of its dataset", dataset: "v0", list: listing{all: []*manifest.Manifest{
			{UploadID: "v0", CreatedAt: day("2099-02-01T00:00:00Z")},
			{UploadID: "v1", DatasetID: "v0", ReplacesManifestID: "v0", CreatedAt: day("2000-01-02T00:00:00Z")}}},
			want: "2099-02-01T00:00:00Z"},
		// Over the full version's dataset: a legacy v1 whose root r the
		// writer read, but the listing doesn't hold, isn't a version of r to
		// a read of r, so a read of r counts nothing from it.
		{name: "a legacy version whose root isn't listed", dataset: "r", list: listing{all: []*manifest.Manifest{
			{UploadID: "v1", PreviousManifestID: "r", CreatedAt: day("2099-04-04T00:00:00Z")}}},
			want: "0001-01-01T00:00:00Z"},
		{name: "as stored", list: listing{all: []*manifest.Manifest{&stamped}}, want: "2099-03-01T00:00:00Z"},
		{name: "past the listing", list: listing{all: []*manifest.Manifest{v1}}, want: "2000-01-02T00:00:00Z"},
		{name: "not listed", list: listing{all: []*manifest.Manifest{v0}}, want: "0001-01-01T00:00:00Z"},
		{name: "the listing refused", list: listing{err: fmt.Errorf("failed to list uploads: %w", denied)},
			want: "0001-01-01T00:00:00Z", warning: []string{"This full version records no not_before",
				"the destination's manifests can't be listed (failed to list uploads: api error AccessDenied",
				"may count it from its own time, before upload v1", "Grant s3:ListBucket on the destination",
				"`cargoship dataset prune` and `cargoship delete` record it on this one when they remove upload v1"}},
		{name: "the listing failed", list: listing{err: errors.New("failed to list uploads: 503 Slow Down")},
			want: "0001-01-01T00:00:00Z", warning: []string{"503 Slow Down", "Fix that so"}, absent: []string{"Grant"}},
		{name: "a manifest refused", list: listing{all: []*manifest.Manifest{v0, v1},
			unreadable: []unreadableManifest{{UploadID: "v9", Err: denied}}}, want: "0001-01-01T00:00:00Z",
			warning: []string{"1 manifest(s) under the destination can't be read: v9", "Grant s3:GetObject"}},
		{name: "a manifest KMS won't open", list: listing{unreadable: []unreadableManifest{{UploadID: "v1",
			Err: fmt.Errorf("open: %w", manifest.ErrEncryptedManifest)}}}, want: "0001-01-01T00:00:00Z",
			warning: []string{"Grant kms:Decrypt"}},
		{name: "a manifest that doesn't parse", list: listing{all: []*manifest.Manifest{v0},
			unreadable: []unreadableManifest{{UploadID: "v1", Err: broken}}}, want: "0001-01-01T00:00:00Z",
			warning: []string{"could not be parsed", "Fix that so"}, absent: []string{"Grant"}},
		{name: "a downgrade off its line", list: listing{all: []*manifest.Manifest{v0, v1},
			unreadable: []unreadableManifest{{UploadID: "v9", Err: downgrade}}}, want: "0001-01-01T00:00:00Z",
			warning: []string{"can't be read: v9"}},
		{name: "a downgrade on its line", list: listing{all: []*manifest.Manifest{v1},
			unreadable: []unreadableManifest{{UploadID: "v0", Err: downgrade}}}, refused: manifest.ErrManifestDowngrade},
		{name: "a downgrade of it", list: listing{unreadable: []unreadableManifest{{UploadID: "v1", Err: downgrade}}},
			refused: manifest.ErrManifestDowngrade},
		{name: "sealed, stored sealed", local: sealed(*local), list: listing{all: []*manifest.Manifest{v0,
			sealed(*v1)}, sources: map[string]manifest.ManifestSource{"v1": {Encrypted: true}}},
			want: "2099-02-01T00:00:00Z"},
		{name: "sealed, stored plaintext", local: sealed(*local), list: listing{all: []*manifest.Manifest{v0, v1}},
			refused: manifest.ErrManifestDowngrade},
		{name: "read sealed, recording none", list: listing{all: []*manifest.Manifest{v0, v1},
			sources: map[string]manifest.ManifestSource{"v0": {Bucket: "b", Key: "p/uploads/v0/manifest.encrypted.json.gz",
				Encrypted: true}}}, refused: manifest.ErrManifestDowngrade},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := tc.local
			if l == nil {
				l = local
			}
			list := func(context.Context) ([]*manifest.Manifest, []unreadableManifest, map[string]manifest.ManifestSource,
				error) {
				return tc.list.all, tc.list.unreadable, tc.list.sources, tc.list.err
			}
			var w bytes.Buffer
			dataset := tc.dataset
			if dataset == "" {
				dataset = "d"
			}
			at, err := listedReplacedTime(context.Background(), &w, list, l, dataset, "/data")
			if tc.refused != nil {
				require.ErrorIs(t, err, tc.refused)
				assert.Contains(t, err.Error(), "refusing to upload a full version of /data in place of upload v1")
				assert.True(t, at.IsZero())
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, at.UTC().Format(time.RFC3339))
			if len(tc.warning) == 0 {
				assert.Empty(t, w.String())
			}
			for _, s := range tc.warning {
				assert.Contains(t, w.String(), s)
			}
			for _, s := range tc.absent {
				assert.NotContains(t, w.String(), s)
			}
		})
	}
}
