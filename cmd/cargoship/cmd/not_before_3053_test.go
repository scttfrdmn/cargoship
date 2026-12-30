package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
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
	local := &manifest.Manifest{UploadID: "v1", ReplacesManifestID: "v0", CreatedAt: day("2000-01-02T00:00:00Z")}
	sealed := func(m *manifest.Manifest) *manifest.Manifest {
		c := *m
		c.Encryption = &manifest.EncryptionMetadata{ManifestEncrypted: true}
		return &c
	}
	broken := errors.New("manifest s3://b/p/uploads/v1/manifest.json.gz exists but could not be parsed")
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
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
		local   *manifest.Manifest
		store   manifest.ChainFetcher
		want    string
		warning []string
		absent  []string
		err     string
		is      error
	}{
		{name: "as stored", store: store(map[string]*manifest.Manifest{"v1": v1}, nil), want: "2099-03-01T00:00:00Z"},
		{name: "the line", store: store(map[string]*manifest.Manifest{"v1": {UploadID: "v1", ReplacesManifestID: "v0",
			CreatedAt: day("2000-01-02T00:00:00Z")}, "v0": v0}, nil), want: "2099-02-01T00:00:00Z"},
		{name: "not stored", store: store(nil, nil), want: "0001-01-01T00:00:00Z"},
		{name: "unreadable", store: store(nil, map[string]error{"v1": broken}), want: "0001-01-01T00:00:00Z",
			err: "can't be read: read its stored manifest: manifest s3://b/p/uploads/v1/manifest.json.gz exists",
			is:  broken},
		// The #3089 review, round 4, finding 2: the store's read goes past a
		// refused encrypted name to a plaintext one, which --prev-manifest's
		// copy, sealed, says is not the manifest stored (#1039).
		{name: "sealed, stored sealed", local: sealed(local), store: store(map[string]*manifest.Manifest{
			"v1": sealed(v1)}, nil), want: "2099-03-01T00:00:00Z"},
		{name: "sealed, stored plaintext", local: sealed(local), store: store(map[string]*manifest.Manifest{"v1": v1},
			nil), want: "0001-01-01T00:00:00Z", err: "--prev-manifest records that upload v1's manifest is " +
			"encrypted, and the one stored for it is plaintext", is: manifest.ErrManifestDowngrade},
		{name: "plaintext, stored sealed", store: store(map[string]*manifest.Manifest{"v1": sealed(v1)}, nil),
			want: "2099-03-01T00:00:00Z"},
		// The #3089 review, round 3, finding 2: v0.56.0 stored a full
		// version a write-only role couldn't read the version of, and so
		// does this one, recording the local file's time, a lower bound.
		{name: "denied", store: store(nil, map[string]error{"v1": fmt.Errorf("download manifest: %w", denied)}),
			want: "2000-01-02T00:00:00Z", warning: []string{"This full version records 2000-01-02T00:00:00Z, upload " +
				"v1's own time as --prev-manifest records it", "a lower bound: S3 or KMS refused the read of its " +
				"stored manifest", "AccessDenied", grantForTime}},
		// The #3089 review, round 4, finding 1: the refusal records the
		// not-found of the current location, which it unwraps to, as a
		// read gives it.
		{name: "denied where a release before v0.44.0 stored it", store: store(nil, map[string]error{
			"v1": &manifest.RootedReadRefusedError{NotFound: fmt.Errorf("failed to download manifest from S3: %w",
				&types.NoSuchKey{}), Bucket: "b", Prefix: "p", UploadID: "v1", Bases: []string{"/p/uploads/"},
				Err: denied}}), want: "2000-01-02T00:00:00Z", warning: []string{"a lower bound", grantForTime}},
		{name: "denied its key", store: store(nil, map[string]error{"v1": fmt.Errorf("open: %w",
			manifest.ErrEncryptedManifest)}), want: "2000-01-02T00:00:00Z", warning: []string{"a lower bound",
			"kms:Decrypt"}},
		{name: "the line unreadable", store: store(map[string]*manifest.Manifest{"v1": v1},
			map[string]error{"v0": denied}), want: "2099-03-01T00:00:00Z",
			warning: []string{"records 2099-03-01T00:00:00Z as the earliest time", "a lower bound", "upload v1 and",
				"AccessDenied", "S3 or KMS refused a read. " + grantForTime}},
		{name: "the line broken", store: store(map[string]*manifest.Manifest{"v1": v1},
			map[string]error{"v0": broken}), want: "2099-03-01T00:00:00Z",
			warning: []string{"a lower bound", "could not be parsed) (#3053)"}, absent: []string{"s3:ListBucket"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var w bytes.Buffer
			l := tc.local
			if l == nil {
				l = local
			}
			at, err := storedLineTime(context.Background(), &w, tc.store, l, "/data")
			assert.Equal(t, tc.want, at.UTC().Format(time.RFC3339))
			if tc.err != "" {
				require.Error(t, err)
				assert.ErrorIs(t, err, tc.is)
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
			for _, s := range tc.absent {
				assert.NotContains(t, w.String(), s)
			}
		})
	}
}
