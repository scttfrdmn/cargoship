package cost

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestUploadLocation pins the one form an upload's location takes in its
// accrual entries (#1472), which a delete (#1473) and reconcile (#1477)
// match by: the prefix without surrounding slashes, as every key under it
// has (#1012), and no prefix at a bucket's root.
func TestUploadLocation(t *testing.T) {
	for _, tc := range []struct{ bucket, prefix, want string }{
		{"b", "", "s3://b"},
		{"b", "/", "s3://b"},
		{"b", "p", "s3://b/p"},
		{"b", "/p/", "s3://b/p"},
		{"b", "p//", "s3://b/p"},
		{"b", "a/b", "s3://b/a/b"},
	} {
		assert.Equal(t, tc.want, UploadLocation(tc.bucket, tc.prefix), "%q %q", tc.bucket, tc.prefix)
	}
}

// TestCanonicalLocation: a usage's location is kept in UploadLocation's
// form, and one that isn't an s3://bucket/prefix is refused.
func TestCanonicalLocation(t *testing.T) {
	for _, tc := range []struct{ in, want, err string }{
		{"", "", ""},
		{"s3://b", "s3://b", ""},
		{"s3://b/", "s3://b", ""},
		{"s3://b/p/", "s3://b/p", ""},
		{"s3://b//p//q/", "s3://b/p//q", ""},
		{"s3://", "", "names no bucket"},
		{"s3:///p", "", "names no bucket"},
		{"b/p", "", "is not an s3://bucket/prefix"},
		{"S3://b/p", "", "is not an s3://bucket/prefix"},
		{"s3://b/p\n", "", "has a control character"},
	} {
		got, err := canonicalLocation(tc.in)
		if tc.err != "" {
			assert.ErrorContains(t, err, tc.err, "%q", tc.in)
			assert.Empty(t, got, "%q", tc.in)
			continue
		}
		require.NoError(t, err, "%q", tc.in)
		assert.Equal(t, tc.want, got, "%q", tc.in)
	}
}

// TestParseLocation: a location is s3://bucket[/prefix], its prefix without
// slashes at either end, and UploadLocation of its parts is its one form.
func TestParseLocation(t *testing.T) {
	for loc, want := range map[string][2]string{
		"s3://b":       {"b", ""},
		"s3://b/":      {"b", ""},
		"s3://b/p/q/":  {"b", "p/q"},
		"s3://b//p":    {"b", "p"},
		"s3://b/p/q/r": {"b", "p/q/r"},
	} {
		bucket, prefix, err := ParseLocation(loc)
		require.NoError(t, err, loc)
		assert.Equal(t, want, [2]string{bucket, prefix}, loc)
		canonical, err := canonicalLocation(loc)
		require.NoError(t, err, loc)
		assert.Equal(t, canonical, UploadLocation(bucket, prefix), loc)
	}
	for _, loc := range []string{"", "b/p", "s3://", "s3:///p", "s3://b/p\n", "https://b/p"} {
		_, _, err := ParseLocation(loc)
		assert.Error(t, err, "%q", loc)
	}
}

// TestRecordCompletedUpload_WarnsWithoutALocation: every record site gives
// its upload's location now (#1867 review, note 3), so an entry recorded
// with none is a site that didn't, and says so: reconcile then checks it
// only under a --location given. One with a location says nothing.
func TestRecordCompletedUpload_WarnsWithoutALocation(t *testing.T) {
	store, _ := localTestStore(t)
	var log bytes.Buffer
	m := testManager(t, store, &log)
	ctx := context.Background()
	usage := func(loc string) []ClassUsage {
		return []ClassUsage{{StorageClass: config.StorageClassStandard, SizeBytes: 1 << 20, Objects: 1, Location: loc}}
	}

	require.NoError(t, m.RecordCompletedUploadByClass(ctx, "at", usage("s3://data/genomics"), "us-east-1", "at", "p", nil))
	assert.NotContains(t, log.String(), "without its location")

	require.NoError(t, m.RecordCompletedUploadByClass(ctx, "none", usage(""), "us-east-1", "none", "p", nil))
	assert.Contains(t, log.String(), "recorded without its location")
	assert.Contains(t, log.String(), "job_id=none")
	assert.Contains(t, log.String(), "--location")

	log.Reset()
	require.NoError(t, m.RecordCompletedUpload(ctx, "single", 1<<20, 1, config.StorageClassStandard, "us-east-1", "single", "p", nil))
	assert.Contains(t, log.String(), "job_id=single", "RecordCompletedUpload takes no location")
}

// TestRecordCompletedUpload_KeepsTheLocation is the #1444 plan's PR 4 in
// the library: an upload's accrual entries keep the location its usage
// gives, in UploadLocation's form, on both stores, through a reload. None
// given is none, as for an adopted entry, and one that isn't a location is
// left out with a warning, and the upload is recorded anyway.
func TestRecordCompletedUpload_KeepsTheLocation(t *testing.T) {
	located := func(loc string) []ClassUsage {
		u := []ClassUsage{twoClassUsage[0], twoClassUsage[1]}
		for i := range u {
			u[i].Location = loc
		}
		return u
	}
	for _, kind := range []string{"local", "s3"} {
		t.Run(kind, func(t *testing.T) {
			var store BudgetStore
			if kind == "local" {
				store, _ = localTestStore(t)
			} else {
				isolateBudgetStore(t)
				store = newTestS3Store(newFakeS3())
			}
			var log bytes.Buffer
			m := testManager(t, store, &log)
			ctx := context.Background()
			require.NoError(t, m.RecordCompletedUploadByClass(ctx, "at", located("s3://data/genomics/"), "us-east-1", "at", "p", nil))
			require.NoError(t, m.RecordCompletedUploadByClass(ctx, "none", located(""), "us-east-1", "none", "p", nil))
			require.NoError(t, m.RecordCompletedUploadByClass(ctx, "bad", located("data/genomics"), "us-east-1", "bad", "p", nil))
			assert.Contains(t, log.String(), "recorded without its location")
			assert.Contains(t, log.String(), `location \"data/genomics\" is not an s3://bucket/prefix`)

			byUpload := map[string][]string{}
			for _, e := range testManager(t, store, nil).accrualBook().ledger().Entries {
				byUpload[e.UploadID] = append(byUpload[e.UploadID], e.Location)
			}
			assert.Equal(t, map[string][]string{
				"at":   {"s3://data/genomics", "s3://data/genomics"},
				"none": {"", ""},
				"bad":  {"", ""},
			}, byUpload, "each class's entry, as stored")
		})
	}
}

// TestIsRootedLocation pins the rooted spelling of a location an accrual
// entry keeps (#2141): s3://b//p, the slash after the bucket a release
// before v0.44.0 kept in the prefix "/p" it recorded for s3://b//p.
func TestIsRootedLocation(t *testing.T) {
	for loc, want := range map[string]bool{
		"s3://b//p": true, "s3://b//p/": true, "s3://b//x//y": true, "s3://b///p": true,
		"s3://b/p": false, "s3://b/p/": false, "s3://b/x//y": false, "s3://b": false, "s3://b/": false, "s3://b//": false,
		"": false, "b//p": false, "s3:///p": false, "s3://b//p\n": false,
	} {
		assert.Equal(t, want, IsRootedLocation(loc), "%q", loc)
	}
}

// TestRecordCompletedUpload_KeepsARootedLocation pins #2141 (b) in the
// library: a record whose usage gives a rooted location, s3://b//p, keeps it
// as given, through a reload, so `budget reconcile` lists the roots a
// release before v0.52.0 stored such an upload's data in. It is matched as
// one at s3://b/p is: reconcile lists s3://b/p for it, once, and judges its
// upload there. Any other location is kept in UploadLocation's form.
func TestRecordCompletedUpload_KeepsARootedLocation(t *testing.T) {
	store, _ := localTestStore(t)
	m := testManager(t, store, nil)
	ctx := context.Background()
	usage := func(loc string) []ClassUsage {
		return []ClassUsage{{StorageClass: config.StorageClassStandard, SizeBytes: 1 << 20, Objects: 1, Location: loc}}
	}
	require.NoError(t, m.RecordCompletedUploadByClass(ctx, "rooted", usage("s3://b//p"), "us-east-1", "rooted", "p", nil))
	require.NoError(t, m.RecordCompletedUploadByClass(ctx, "slash", usage("s3://b//p/"), "us-east-1", "slash", "p", nil))
	require.NoError(t, m.RecordCompletedUploadByClass(ctx, "plain", usage("s3://b/p/"), "us-east-1", "plain", "p", nil))

	reloaded := testManager(t, store, nil)
	byUpload := map[string]string{}
	for _, e := range reloaded.AccrualLedger().Entries {
		byUpload[e.UploadID] = e.Location
	}
	assert.Equal(t, map[string]string{"rooted": "s3://b//p", "slash": "s3://b//p/", "plain": "s3://b/p"}, byUpload)
	assert.Equal(t, []string{"s3://b/p"}, reloaded.ReconcileLocations("p"))
	assert.Equal(t, []string{"plain", "rooted", "slash"}, reloaded.ReconcileOpenUploads("s3://b/p"))
	assert.Equal(t, []string{"plain", "rooted", "slash"}, reloaded.ReconcileOpenUploads("s3://b//p"))
}
