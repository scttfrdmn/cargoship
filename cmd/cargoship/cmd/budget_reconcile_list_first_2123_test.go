package cmd

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// getsDenied is f with every GET denied (AccessDenied), as a role without
// s3:GetObject on the manifests is.
type getsDenied struct{ *fakeBuckets }

func (d getsDenied) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	d.got = append(d.got, aws.ToString(in.Key))
	return nil, &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
}

// typedUploadV is a direct upload V under x//y since #2052: its manifest and
// its one file, t.txt, 5 bytes, under x//y/uploads/V/, and nothing under the
// prefix as path.Join cleaned it, x/y.
func typedUploadV() (*manifest.Manifest, *fakeBuckets) {
	const t = "x//y/uploads/V/files/t.txt"
	m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: "x//y", SourcePath: "/src",
		Files: []manifest.FileEntry{{Path: "/src/t.txt", S3Key: t, Size: 5}}}
	f := &fakeBuckets{pageSize: 1000}
	f.put("b", t, 5, s3types.ObjectStorageClassStandard, cleanedAt)
	return m, f
}

// typedV is typedUploadV as a listing counts it.
var typedV = cost.ListedUpload{Manifest: true, Newest: cleanedAt,
	Data: map[string]cost.ListedClass{"STANDARD": {Bytes: 5, Objects: 1, Oldest: cleanedAt, Newest: cleanedAt}}}

// TestListReconcileLocation_ListsTheCleanedRootBeforeTheManifest pins #2123.
// Under a prefix path.Join changes, reconcile read each direct upload's
// manifest, to count the files a direct upload before #2052 stored under the
// prefix cleaned, and an upload it couldn't read had none of its data
// counted (manifest_only), though one stored since #2052 has every file under
// the prefix as typed, where the listing counts it. It lists the upload's
// root under the prefix cleaned first now, and reads no manifest when that
// holds nothing: the upload is counted as under any other prefix, whatever
// its manifest is.
func TestListReconcileLocation_ListsTheCleanedRootBeforeTheManifest(t *testing.T) {
	for _, tc := range []struct {
		name string
		// get is how the manifest's GET is answered: "" serves it; "denied"
		// denies it; "missing" answers NoSuchKey; "garbled" serves bytes that
		// don't decode; "another" serves one that records upload A.
		get string
		// records is a file's path under /src the manifest records too, 50
		// B, at key, which isn't stored.
		records, key string
	}{
		{name: "a manifest it can read"},
		{name: "a manifest S3 denies the read of", get: "denied"},
		{name: "a manifest S3 doesn't serve", get: "missing"},
		{name: "a manifest that doesn't decode", get: "garbled"},
		{name: "a manifest that records another upload", get: "another"},
		{name: "a key shaped like a chunk there, not stored", records: "shard-0/chunk-0.tar.zst", key: "x/y/uploads/V/shard-0/chunk-0.tar.zst"},
		{name: "a key in neither root, not stored", records: "elsewhere/c.txt", key: "x//y/elsewhere/c.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, f := typedUploadV()
			if tc.records != "" {
				m.Files = append(m.Files, manifest.FileEntry{Path: "/src/" + tc.records, S3Key: tc.key, Size: 50})
			}
			const key = "x//y/uploads/V/manifest.json.gz"
			var c reconcileClient = f
			switch tc.get {
			case "missing":
				f.put("b", key, 9, s3types.ObjectStorageClassStandard, cleanedAt)
			case "garbled":
				storeBody2095(f, key, []byte("{not a manifest"))
			case "another":
				m.UploadID = "A"
				storeManifest2095(t, f, key, m)
			default:
				storeManifest2095(t, f, key, m)
				if tc.get == "denied" {
					c = getsDenied{f}
				}
			}

			var warned bytes.Buffer
			got, missing, err := listReconcileLocation(context.Background(), c, "b", "x//y", &warned)
			require.NoError(t, err)
			assert.False(t, missing)
			assert.Empty(t, warned.String(), "nothing to warn of")
			assert.Equal(t, map[string]cost.ListedUpload{"V": typedV}, withoutSmall(t, got), "counted from its root under the prefix as typed")
			assert.Empty(t, f.got, "no manifest is read")
			assert.Contains(t, f.listed, "b/x/y/uploads/V/", "its root under the prefix cleaned is listed")
		})
	}
}

// TestListReconcileLocation_ADeniedListingOfTheCleanedRootReadsTheManifest
// pins #2123's fallback. S3 denying the listing of the upload's root under
// the prefix cleaned, as a policy whose s3:ListBucket has an s3:prefix
// condition does, says nothing of what is there, so the manifest is read, as
// before #2123: an upload it records no file there of, nor a file a resume
// may have kept a copy of there, is counted; one it can't read is left
// unmeasured, and warned of.
//
// #2149: a manifest that records a file in its files/ root under the prefix
// as typed records one a resume may have kept a copy of there (#2125), which
// reconcile counts now, so its upload is left unmeasured, and warned of, as
// one whose manifest records a file there is. So every direct upload under
// such a prefix is: one whose manifest records its files under the prefix
// cleaned, as each before #2052 does, already was. Only a manifest that
// records no file there, nor one a copy can be of, is counted, and no
// release writes one: the first row is synthetic, a file at
// x//y/uploads/V/t.txt, outside the files/ root a copy is taken from
// (manifest.CleanedCopyKey). It pins that the hold is of the copies.
func TestListReconcileLocation_ADeniedListingOfTheCleanedRootReadsTheManifest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		unread bool // the manifest has no body: a GET of it answers NoSuchKey
		// outside is the upload's file at x//y/uploads/V/t.txt, outside its
		// files/ root, as no release stores one.
		outside bool
		want    cost.ListedUpload
		warns   string
	}{
		{name: "a manifest that records no file a copy can be of, which no release writes", outside: true, want: typedV},
		{name: "a manifest that records a file a copy there can be of",
			want: cost.ListedUpload{Manifest: true, Newest: cleanedAt, Unmeasured: unmeasuredXY},
			warns: `warning: S3 denied listing the upload's root under the prefix cleaned, "s3://b/x/y/uploads/V/" ` +
				`(list "s3://b/x/y/uploads/V/": api error AccessDenied: Access Denied)` + refusedV},
		{name: "a manifest S3 doesn't serve", unread: true,
			want: cost.ListedUpload{Manifest: true, Newest: cleanedAt, Unmeasured: unmeasuredXY},
			warns: `warning: read the manifest "s3://b/x//y/uploads/V/manifest.json.gz": NoSuchKey: The specified key does not exist.` +
				refusedV},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, f := typedUploadV()
			if tc.outside {
				const outside = "x//y/uploads/V/t.txt"
				f = &fakeBuckets{pageSize: 1000}
				f.put("b", outside, 5, s3types.ObjectStorageClassStandard, cleanedAt)
				m.Files[0].S3Key = outside
			}
			f.deniedPrefixes = map[string]bool{"b/x/y/uploads/V/": true}
			const key = "x//y/uploads/V/manifest.json.gz"
			if tc.unread {
				f.put("b", key, 9, s3types.ObjectStorageClassStandard, cleanedAt)
			} else {
				storeManifest2095(t, f, key, m)
			}

			var warned bytes.Buffer
			got, _, err := listReconcileLocation(context.Background(), f, "b", "x//y", &warned)
			require.NoError(t, err)
			assert.Equal(t, tc.warns, warned.String())
			assert.Equal(t, map[string]cost.ListedUpload{"V": tc.want}, withoutSmall(t, got))
			assert.Equal(t, []string{key}, f.got, "the manifest is read")
		})
	}
}

// TestListReconcileLocation_ListsTheCleanedRootOnce pins #2123's request
// shape for a direct upload before #2052, whose files are under the prefix
// cleaned: that root is listed once, before the manifest is read, and its
// listing counts the files; then Holding asks of it once, for a manifest. It
// was listed last, after the manifest's read and Holding.
func TestListReconcileLocation_ListsTheCleanedRootOnce(t *testing.T) {
	m, files := claimsUploadV()
	f := &fakeBuckets{pageSize: 1000}
	for _, k := range files {
		f.put("b", k, 1, s3types.ObjectStorageClassStandard, cleanedAt)
	}
	storeManifest2095(t, f, "x//y/uploads/V/manifest.json.gz", m)
	got, _, err := listReconcileLocation(context.Background(), f, "b", "x//y", nil)
	require.NoError(t, err)
	assert.Equal(t, map[string]cost.ListedUpload{"V": {Manifest: true, Newest: cleanedAt,
		Data: map[string]cost.ListedClass{"STANDARD": {Bytes: 2, Objects: 2, Oldest: cleanedAt, Newest: cleanedAt}}}}, withoutSmall(t, got))
	var cleaned []string
	for _, l := range f.listed {
		if strings.HasPrefix(l, "b/x/y/") {
			cleaned = append(cleaned, l)
		}
	}
	assert.Equal(t, []string{"b/x/y/uploads/V/", "b/x/y/uploads/V/manifest.", "b/x/y//uploads/V/manifest."}, cleaned,
		"listed once, then asked for a manifest, in both spellings of the root (Holding)")
	assert.Equal(t, []string{"x//y/uploads/V/manifest.json.gz"}, f.got)
}

// requestLog is f with each request it answers logged in order: a LIST as
// "LIST <prefix>", with " after <token>" for a page after the first, and a
// GET as "GET <key>". A LIST of a page of deniedPages after its first is
// denied (AccessDenied). The first page of emptyFirst is truncated and holds
// nothing, as ListObjectsV2 may answer ("some or all (up to 1,000)"), and an
// S3-compatible gateway that filters what it lists does: its token, the
// prefix, goes on from the start.
type requestLog struct {
	*fakeBuckets
	log         []string
	deniedPages string
	emptyFirst  string
}

func (r *requestLog) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	prefix := aws.ToString(in.Prefix)
	line := "LIST " + prefix
	if in.ContinuationToken != nil {
		line += " after " + aws.ToString(in.ContinuationToken)
	}
	r.log = append(r.log, line)
	switch {
	case in.ContinuationToken != nil && prefix == r.deniedPages:
		return nil, &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	case in.ContinuationToken == nil && prefix == r.emptyFirst:
		return &s3.ListObjectsV2Output{IsTruncated: aws.Bool(true), NextContinuationToken: aws.String(prefix)}, nil
	}
	return r.fakeBuckets.ListObjectsV2(ctx, in, opts...)
}

func (r *requestLog) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	r.log = append(r.log, "GET "+aws.ToString(in.Key))
	return r.fakeBuckets.GetObject(ctx, in, opts...)
}

// TestListReconcileLocation_HoldsOnePageOfTheCleanedRoot pins #2137's
// review, Low. #2123 listed an upload's whole root under the prefix cleaned,
// and held every object listed there, before it read the manifest, which
// doubled what reconcile held of a direct upload before #2052 with many
// files there: main counted them as they were listed. It holds the root's
// first page alone now, reads and checks the manifest, and counts the rest
// as they are listed: what it counts is what one page counts, and an upload
// it refuses has no page after the first listed. S3 denying a later page
// refuses the upload, as a denied first page does; and one denying the first
// is asked nothing more of the root, not Holding, nor the first page again.
// A first page that is truncated and empty is gone on from, to the first
// page that holds an object (round 2).
func TestListReconcileLocation_HoldsOnePageOfTheCleanedRoot(t *testing.T) {
	const root = "x/y/uploads/V/"
	counted := cost.ListedUpload{Manifest: true, Newest: cleanedAt,
		Data: map[string]cost.ListedClass{"STANDARD": {Bytes: 2, Objects: 2, Oldest: cleanedAt, Newest: cleanedAt}}}
	refused := cost.ListedUpload{Manifest: true, Newest: cleanedAt, Unmeasured: unmeasuredXY}
	read := []string{"LIST " + root, "GET x//y/uploads/V/manifest.json.gz", "LIST " + root + "manifest.", "LIST x/y//uploads/V/manifest."}
	for _, tc := range []struct {
		name     string
		pageSize int
		another  bool // the root holds a manifest, another upload's
		denied   bool // S3 denies a LIST of the root's pages after the first
		first    bool // S3 denies a LIST of the root's first page, and of every other
		empty    bool // the root's first page is truncated and holds nothing
		want     cost.ListedUpload
		requests []string // those of the root, and the GETs, in order
		warns    string
	}{
		{name: "one page", pageSize: 1000, want: counted, requests: read},
		{name: "an object a page", pageSize: 1, want: counted,
			requests: append(slices.Clone(read), "LIST "+root+" after "+root+"files/a.txt", "LIST "+root+" after "+root+"files/b.txt")},
		{name: "refused, with another upload's manifest in the root", pageSize: 1, another: true, want: refused,
			requests: read[:3], warns: `the root "s3://b/x/y/uploads/V/" holds a manifest, another upload's, whose files these are`},
		{name: "a later page denied", pageSize: 1, denied: true, want: refused,
			requests: append(slices.Clone(read), "LIST "+root+" after "+root+"files/a.txt"),
			warns:    `S3 denied listing the upload's root under the prefix cleaned, "s3://b/x/y/uploads/V/" (`},
		{name: "the first page denied", pageSize: 1, first: true, want: refused, requests: read[:2],
			warns: `S3 denied listing the upload's root under the prefix cleaned, "s3://b/x/y/uploads/V/" (`},
		// #2137 review, round 2, Low: an empty first page that is truncated
		// isn't an empty root. Taken for one, the upload was counted from
		// its root under the prefix as typed alone, and a resize booked its
		// files under the prefix cleaned deleted, which never were.
		{name: "an empty first page, truncated", pageSize: 1000, empty: true, want: counted,
			requests: slices.Concat(read[:1], []string{"LIST " + root + " after " + root}, read[1:])},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, files := claimsUploadV()
			r := &requestLog{fakeBuckets: &fakeBuckets{pageSize: tc.pageSize}}
			if tc.denied {
				r.deniedPages = root
			}
			if tc.first {
				r.deniedPrefixes = map[string]bool{"b/" + root: true}
			}
			if tc.empty {
				r.emptyFirst = root
			}
			// g.txt is an object there no entry records, beside files/, where
			// a resume's sweep doesn't look, so it holds nothing (#2160).
			for _, k := range append(files, root+"g.txt") {
				r.put("b", k, 1, s3types.ObjectStorageClassStandard, cleanedAt)
			}
			if tc.another {
				r.put("b", root+manifest.ManifestFileNameGZ, 1, s3types.ObjectStorageClassStandard, cleanedAt)
			}
			storeManifest2095(t, r.fakeBuckets, "x//y/uploads/V/manifest.json.gz", m)
			var warn bytes.Buffer
			got, missing, err := listReconcileLocation(context.Background(), r, "b", "x//y", &warn)
			require.NoError(t, err)
			require.False(t, missing)
			assert.Equal(t, map[string]cost.ListedUpload{"V": tc.want}, withoutSmall(t, got))
			var requests []string
			for _, l := range r.log {
				if strings.HasPrefix(l, "LIST x/y/") || strings.HasPrefix(l, "GET ") {
					requests = append(requests, l)
				}
			}
			assert.Equal(t, tc.requests, requests, "the root's first page, the manifest, then the rest of the root's pages")
			if tc.warns == "" {
				assert.Empty(t, warn.String())
			} else {
				assert.Contains(t, warn.String(), tc.warns)
			}
		})
	}
}
