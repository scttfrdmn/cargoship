package cmd

import (
	"bytes"
	"context"
	"maps"
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// storeManifestAt2656 stores m in f at key, gzipped, listed in STANDARD at
// at, after the data it names, as a writer stores a manifest.
func storeManifestAt2656(t *testing.T, f *fakeBuckets, key string, m *manifest.Manifest, at time.Time) {
	t.Helper()
	body, err := m.ToJSONCompressed()
	require.NoError(t, err)
	f.put("b", key, int64(len(body)), s3types.ObjectStorageClassStandard, at)
	if f.bodies == nil {
		f.bodies = map[string]map[string][]byte{"b": {}}
	}
	f.bodies["b"][key] = body
}

// TestListReconcileLocation_AManifestStoredAgainOverACleanedRootIsRefused
// pins #2656, item 1. For a direct upload before #2052 to x//y, the manifest
// decides which objects of its root under the prefix cleaned, x/y/uploads/V/,
// are counted, and reconcile reads it without the trust guard.
//
// One stored again recording a.txt alone would have --apply book b.txt
// deleted while it stays billed. That one was refused before the fix: b.txt
// is an object in that root's files/ that the manifest doesn't record, a
// stray (#2160, sweptKept). But one recording no file there, a chunked
// upload's, was taken at its word ("none stored under cleaned"), and an
// upload whose root holds an object named as a chunk is wasn't read at all,
// so reconcile counted none of the files there, and --apply booked them
// deleted. Their strays are refused now too. Where S3 denies listing that
// root, the upload is held whatever its manifest records, and the manifest
// isn't read (maintainer decision D1). A genuine upload that has nothing
// there, where the listing is allowed, is counted as its listing has it.
func TestListReconcileLocation_AManifestStoredAgainOverACleanedRootIsRefused(t *testing.T) {
	const chunk = "x//y/uploads/V/shard-0/chunk-0.tar.zst"
	own := map[string]cost.ListedClass{"GLACIER_IR": {Bytes: 30, Objects: 2, Oldest: cleanedAt, Newest: cleanedAt.Add(time.Hour)}}
	for _, tc := range []struct {
		name   string
		files  int    // how many of a.txt and b.txt it records, under x/y/uploads/V/files/
		chunk  bool   // it records chunk, which is stored
		stored bool   // a.txt and b.txt are stored under x/y/uploads/V/files/
		dummy  bool   // an object named as chunk is, which it doesn't record, is stored in STANDARD
		denied bool   // S3 denies listing x/y/uploads/V/
		warns  string // the warning, "" for none and V counted as listed
	}{
		{name: "the upload's own", files: 2, stored: true},
		// An upload whose root holds an object named as a chunk is was
		// taken for a chunked one, and its manifest wasn't read.
		{name: "the upload's own, with an object named as a chunk stored in its root", files: 2, stored: true, dummy: true},
		{name: "stored again, recording one file", files: 1, stored: true, warns: strayV("x/y/uploads/V/files/b.txt", "")},
		{name: "stored again, recording a chunk and no file there", chunk: true, stored: true,
			warns: strayV("x/y/uploads/V/files/a.txt", "1 more object")},
		// #2656 review, finding 1: one naming a chunk that is stored passed
		// the check that replaced D1.
		{name: "stored again, recording a chunk, where S3 denies listing that root", chunk: true, stored: true, denied: true,
			warns: deniedXY},
		// #2656 review, finding 2: a genuine upload with nothing there.
		{name: "a chunked upload's own, nothing there", chunk: true},
		{name: "an empty upload's own, nothing there"},
		{name: "a chunked upload's own, where S3 denies listing that root", chunk: true, denied: true, warns: deniedXY},
		{name: "an empty upload's own, where S3 denies listing that root", denied: true, warns: deniedXY},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, files := claimsUploadV()
			m.Files[0].Size, m.Files[1].Size = 10, 20
			m.Files = m.Files[:tc.files]
			f := &fakeBuckets{pageSize: 1}
			if tc.stored {
				f.put("b", files[0], 10, s3types.ObjectStorageClassGlacierIr, cleanedAt)
				f.put("b", files[1], 20, s3types.ObjectStorageClassGlacierIr, cleanedAt.Add(time.Hour))
			}
			if tc.chunk {
				m.Chunks, m.TotalChunks = []manifest.ChunkEntry{{S3Key: chunk, CompressedSize: 1}}, 1
				f.put("b", chunk, 1, s3types.ObjectStorageClassGlacierIr, cleanedAt)
			}
			if tc.dummy {
				f.put("b", chunk, 1, s3types.ObjectStorageClassStandard, cleanedAt)
			}
			const key = "x//y/uploads/V/manifest.json.gz"
			stored := cleanedAt.Add(2 * time.Hour)
			storeManifestAt2656(t, f, key, m, stored)
			if tc.denied {
				f.deniedPrefixes = map[string]bool{"b/x/y/uploads/V/": true}
			}

			var warned bytes.Buffer
			got, missing, err := listReconcileLocation(context.Background(), f, "b", "x//y", &warned)
			require.NoError(t, err)
			assert.False(t, missing)
			v := withoutSmall(t, got)["V"]
			if tc.warns == "" {
				assert.Empty(t, warned.String())
				assert.Empty(t, v.Unmeasured)
				if tc.stored {
					assert.Equal(t, own["GLACIER_IR"], v.Data["GLACIER_IR"], "V's files under x/y are counted")
				}
				return
			}
			assert.Equal(t, cost.ListedUpload{Manifest: true, Newest: stored, Unmeasured: unmeasuredXY}, v, "none of V is counted")
			assert.Equal(t, tc.warns, warned.String())
			if tc.denied {
				assert.Empty(t, f.got, "the manifest isn't read")
			}
		})
	}
}

// TestListReconcileLocation_MeasuresARootedUploadMovedToTheCleanedRoot pins
// #2656 review, finding 3. A direct upload a release before v0.44.0 stored
// for s3://b//x//y records "/x//y" and its files under /x/y/uploads/V/; moved
// to x/y/uploads/V/, with nothing left under its rooted roots, it is read
// unrooted (manifest.HeldRooted marks it), and reconcile counts its files
// there where the listing is allowed. Where S3 denies listing that root, it
// is held (D1), its manifest unread.
func TestListReconcileLocation_MeasuresARootedUploadMovedToTheCleanedRoot(t *testing.T) {
	for _, tc := range []struct {
		name   string
		denied bool
	}{
		{name: "listed"},
		{name: "S3 denies listing its root under the prefix cleaned", denied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: "/x//y", SourcePath: "/src",
				Files: []manifest.FileEntry{{Path: "/src/a.txt", S3Key: "/x/y/uploads/V/files/a.txt", Size: 10}}}
			f := &fakeBuckets{pageSize: 1}
			f.put("b", "x/y/uploads/V/files/a.txt", 10, s3types.ObjectStorageClassStandard, cleanedAt)
			storeManifestAt2656(t, f, "x//y/uploads/V/manifest.json.gz", m, cleanedAt.Add(time.Hour))
			if tc.denied {
				f.deniedPrefixes = map[string]bool{"b/x/y/uploads/V/": true}
			}
			var warned bytes.Buffer
			got, _, err := listReconcileLocation(context.Background(), f, "b", "x//y", &warned)
			require.NoError(t, err)
			v := withoutSmall(t, got)["V"]
			if tc.denied {
				assert.Equal(t, deniedXY, warned.String())
				assert.Equal(t, unmeasuredXY, v.Unmeasured)
				return
			}
			assert.Empty(t, warned.String())
			assert.Empty(t, v.Unmeasured)
			assert.Equal(t, int64(10), v.Data["STANDARD"].Bytes, "its file moved under the prefix cleaned is counted")
		})
	}
}

// TestBudgetReconcile_HoldsARootedUploadWhoseManifestRecordsThePrefix pins
// #2656, item 2, and maintainer decision D1. Where S3 denies listing an
// upload's rooted roots, reconcile read its manifest under p/uploads/V/, and
// one that records p and names nothing under a rooted root left the entry as
// the listing has it. A v0.44.0-v0.51.1 resume of a rooted state stored its
// data under /p/uploads/V/, the chunks it made under p/uploads/V/, and
// recorded "/p". Someone who may PutObject under p stored a manifest again
// that records p, naming nothing, or naming a chunk stored under
// p/uploads/V/, and --apply booked the data under /p/uploads/V/ deleted while
// it stays billed. The entry is held now whatever the manifest records, and
// the hold says why, and names the grant. That holds a genuine upload too,
// a deletion-only version or an empty one (finding 2), on every run until
// the grant; where the listing is allowed, such an upload, with nothing
// under its rooted roots, is left as its listing has it.
func TestBudgetReconcile_HoldsARootedUploadWhoseManifestRecordsThePrefix(t *testing.T) {
	const (
		own    = "p/uploads/V/shard-0/chunk-0.tar.zst"
		rooted = "/p/uploads/V/shard-0/chunk-1.tar.zst"
	)
	const why = `S3 denied listing "s3://b//p/uploads/", where a release before v0.52.0 stored an upload to s3://b//p and ` +
		`"s3://b//p//uploads/", where a release before v0.52.0 stored an upload to s3://b//p/ (api error AccessDenied: Access ` +
		`Denied), so whether objects of it are stored there can't be told, and its manifest doesn't tell, as anyone who may ` +
		`store objects under the prefix can store one again (#2656): reconcile counts none of its data, since a count without ` +
		`them would book them as deleted. It holds the entry until those listings succeed: allow s3:ListBucket on bucket "b" ` +
		`for the prefixes "/p/uploads/" and "/p//uploads/"`
	manifestOf := func(keys ...string) *manifest.Manifest {
		m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: "p", TotalChunks: len(keys)}
		for _, k := range keys {
			m.Chunks = append(m.Chunks, manifest.ChunkEntry{S3Key: k, CompressedSize: 15})
		}
		return m
	}
	for _, tc := range []struct {
		name   string
		stored []string           // V's data objects
		m      *manifest.Manifest // V's manifest
		denied bool               // S3 denies listing V's rooted roots
	}{
		{name: "stored again, recording p and naming nothing", stored: []string{own, rooted}, m: manifestOf(), denied: true},
		{name: "stored again, recording p and naming a chunk that is stored", stored: []string{own, rooted}, m: manifestOf(own),
			denied: true},
		{name: "a deletion-only version, which names nothing", stored: []string{own}, m: manifestOf(), denied: true},
		{name: "listed: a deletion-only version, nothing under its rooted roots", m: manifestOf()},
		{name: "listed: a chunked upload, nothing under its rooted roots", stored: []string{own}, m: manifestOf(own)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger := reconcileStore(t)
			f := &fakeBuckets{pageSize: 1, deniedPrefixes: map[string]bool{}}
			for _, k := range tc.stored {
				f.put("b", k, 15, s3types.ObjectStorageClassStandard, time.Now().Add(-48*time.Hour))
			}
			storeManifestAt2656(t, f, "p/uploads/V/manifest.json.gz", tc.m, time.Now().Add(-47*time.Hour))
			if tc.denied {
				f.deniedUnder = []string{"b//"} // a policy whose s3:ListBucket covers only p/*
			}
			recordV2136(t, "s3://b/p")
			originAs2141(t, ledger, "V", cost.AccrualAdopted)

			out, err := reconcileRun(t, f, reconcileOptions{apply: true})
			require.NoError(t, err, out)
			t.Log(out)
			e := entryV2136(t)
			if !tc.denied {
				// A deletion-only version with nothing stored is left as it is
				// for its own reason (a direct upload before v0.31.0), not for
				// its rooted roots.
				assert.NotContains(t, out, "S3 denied listing", "the listing is allowed, and shows nothing of V there")
				assert.NotContains(t, out, "rooted roots")
				return
			}
			assert.Contains(t, out, why)
			assert.Regexp(t, `manifest_only\s+"V"`, out)
			assert.NotContains(t, out, "resized", "V's objects under its rooted root may be stored")
			assert.Empty(t, e.Closes, "the reconcile books none of V as deleted")
			assert.Equal(t, int64(2), e.Objects)
			assert.Empty(t, f.got, "no manifest is read: none shows what the listing would")
		})
	}
}

// TestScuttleRecord_AManifestStoredAgainOverACleanedRootKeepsTheEntryOpen
// pins #2656 for a scuttle of x//y/, which leaves what is under the prefix
// cleaned, x/y/uploads/V/, billed. A chunked upload's manifest that records
// no file there stood for none of the upload being there, so the scuttle
// closed V's entry whole. One stored again, naming a chunk and none of the
// files a direct upload V stored there, closed it while they stay billed.
// What is left there is counted as V's now, as for a direct upload. Where S3
// denies listing that root, the scuttle refuses before it deletes anything,
// and names the grant (maintainer decision D1).
func TestScuttleRecord_AManifestStoredAgainOverACleanedRootKeepsTheEntryOpen(t *testing.T) {
	const (
		own   = "x//y/uploads/V/manifest.json.gz"
		root  = "x/y/uploads/V/files/"
		chunk = "x//y/uploads/V/shard-0/chunk-0.tar.zst"
	)
	for _, tc := range []struct {
		name   string
		stored bool // chunk is stored, as the upload's own
		files  bool // a direct upload's files are under root
		denied bool // S3 denies listing x/y/uploads/V/
		whole  bool // V's entry is closed whole
	}{
		{name: "stored again, naming a chunk, over a direct upload's files", files: true},
		{name: "and S3 denies listing that root", files: true, denied: true},
		{name: "a chunked upload's own, where S3 denies listing that root", stored: true, denied: true},
		{name: "a chunked upload's own, nothing there", stored: true, whole: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := time.Now().Add(-time.Hour)
			reconcileStore(t)
			m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: "x//y", SourcePath: "/src",
				Chunks: []manifest.ChunkEntry{{S3Key: chunk, CompressedSize: 1}}, TotalChunks: 1}
			f := &fakeBuckets{pageSize: 1}
			if tc.files {
				f.put("b", root+"a.txt", 10, s3types.ObjectStorageClassStandard, at)
				f.put("b", root+"b.txt", 20, s3types.ObjectStorageClassStandard, at)
			}
			if tc.stored {
				f.put("b", chunk, 1, s3types.ObjectStorageClassStandard, at)
			}
			storeManifest2095(t, f, own, m)
			record2135(t, "V", 30, 2)
			if tc.denied {
				f.deniedPrefixes = map[string]bool{"b/x/y/uploads/V/": true}
				ctx := context.Background()
				before, err := listObjectsUnder(ctx, f, "b", []string{"x//y/"})
				require.NoError(t, err)
				err = refuseUnlistedCleaned("b", "x//y/", cleanedRootsKept(ctx, f, "b", "x//y/", maps.Keys(before)))
				require.Error(t, err, "the scuttle refuses, in a dry run too")
				assert.Contains(t, err.Error(), `refusing to scuttle s3://b/x//y/: the listing of upload V's root under the `+
					`prefix cleaned, s3://b/x/y/uploads/V/ (`)
				assert.Contains(t, err.Error(), "Nothing was deleted")
				assert.Contains(t, err.Error(), `Allow s3:ListBucket on bucket "b" for "x/y/uploads/", then scuttle again`)
				return
			}

			out, errOut := scuttle2165(t, f, f, "x//y/")
			t.Log(out, errOut)

			vs := accrualEntryOf(t, "V")
			require.Len(t, vs, 1)
			if tc.whole {
				require.Len(t, vs[0].Closes, 1, "%+v", vs[0].Closes)
				assert.True(t, vs[0].Closes[0].Whole, "none of V is left: its entry is closed whole")
				return
			}
			for _, c := range vs[0].Closes {
				assert.False(t, c.Whole, "V's files under x/y/uploads/V/files/ stay billed: its entry isn't closed whole")
			}
			assert.Len(t, openEntries2135(t, "V"), 1, "and accrues")
		})
	}
}
