package cmd

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// kms2656 is the KMS key the #2656 pins store a dataset's data under.
const kms2656 = "arn:aws:kms:us-east-1:111122223333:key/2656"

// underKMS2656 records each of keys in f's bucket b as stored under kms2656.
func underKMS2656(f *fakeBuckets, keys ...string) {
	if f.kms == nil {
		f.kms = map[string]string{}
	}
	for _, k := range keys {
		f.kms["b/"+k] = kms2656
	}
}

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
// One stored again outside KMS, recording a.txt alone, would have --apply
// book b.txt deleted while it stays billed. That one was refused before the
// fix: b.txt is an object in that root's files/ that the manifest doesn't
// record, a stray (#2160, sweptKept). But one recording no file there, a
// chunked upload's, was taken at its word: "none stored under cleaned", so
// reconcile counted none of the files there, and --apply booked them
// deleted. Its strays are refused now too. Where S3 denies listing that root,
// its word is taken only when it is one a read trusts and names an object
// stored in its root under x//y (unrootedUnshown).
func TestListReconcileLocation_AManifestStoredAgainOverACleanedRootIsRefused(t *testing.T) {
	const chunk = "x//y/uploads/V/shard-0/chunk-0.tar.zst"
	own := map[string]cost.ListedClass{"GLACIER_IR": {Bytes: 30, Objects: 2, Oldest: cleanedAt, Newest: cleanedAt.Add(time.Hour)}}
	for _, tc := range []struct {
		name    string
		planted bool   // stored again outside KMS
		files   int    // how many of a.txt and b.txt it records, under x/y/uploads/V/files/
		chunk   bool   // it records chunk, and chunk is stored outside KMS
		denied  bool   // S3 denies listing x/y/uploads/V/
		dummy   bool   // an object named as chunk is, which it doesn't record, is stored in STANDARD
		warns   string // the warning, "" for none and V counted whole
	}{
		{name: "the upload's own, stored under its data's key", files: 2},
		// An upload whose root holds an object named as a chunk is was
		// taken for a chunked one, and its manifest wasn't read.
		{name: "the upload's own, with an object named as a chunk stored in its root", files: 2, dummy: true},
		{name: "stored again outside KMS, recording one file", planted: true, files: 1,
			warns: strayV("x/y/uploads/V/files/b.txt", "")},
		{name: "stored again outside KMS, recording a chunk and no file there", planted: true, chunk: true,
			warns: strayV("x/y/uploads/V/files/a.txt", "1 more object")},
		{name: "and S3 denies listing that root", planted: true, denied: true,
			warns: `S3 denied listing the upload's root under the prefix cleaned, "s3://b/x/y/uploads/V/"`},
		{name: "a chunked upload's own, naming its chunk stored, where S3 denies listing that root", chunk: true, denied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, files := claimsUploadV()
			m.Files[0].Size, m.Files[1].Size = 10, 20
			m.Files = m.Files[:tc.files]
			m.Encryption = &manifest.EncryptionMetadata{DataKMSKeyID: kms2656}
			f := &fakeBuckets{pageSize: 1}
			f.put("b", files[0], 10, s3types.ObjectStorageClassGlacierIr, cleanedAt)
			f.put("b", files[1], 20, s3types.ObjectStorageClassGlacierIr, cleanedAt.Add(time.Hour))
			underKMS2656(f, files...)
			if tc.chunk {
				m.Chunks, m.TotalChunks = []manifest.ChunkEntry{{S3Key: chunk, CompressedSize: 1}}, 1
				f.put("b", chunk, 1, s3types.ObjectStorageClassGlacierIr, cleanedAt)
			}
			if tc.dummy {
				f.put("b", chunk, 1, s3types.ObjectStorageClassStandard, cleanedAt)
			}
			if tc.planted || tc.chunk {
				m.Encryption = nil
			}
			const key = "x//y/uploads/V/manifest.json.gz"
			stored := cleanedAt.Add(2 * time.Hour)
			storeManifestAt2656(t, f, key, m, stored)
			if !tc.planted && !tc.chunk {
				underKMS2656(f, key)
			}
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
				if !tc.chunk {
					assert.Equal(t, own["GLACIER_IR"], v.Data["GLACIER_IR"], "V's files under x/y are counted")
				}
				return
			}
			assert.Equal(t, cost.ListedUpload{Manifest: true, Newest: stored, Unmeasured: unmeasuredXY}, v, "none of V is counted")
			if strings.HasPrefix(tc.warns, "warning: ") {
				assert.Equal(t, tc.warns, warned.String())
				return
			}
			assert.Contains(t, warned.String(), tc.warns)
			assert.Contains(t, warned.String(), `and the manifest "s3://b/x//y/uploads/V/manifest.json.gz" records no file `+
				`there, but its manifest names no object stored in its root under "s3://b/x//y"`)
		})
	}
}

// TestBudgetReconcile_HoldsARootedUploadWhoseManifestNoReadTrusts pins
// #2656, item 2. Where S3 denies listing an upload's rooted roots, reconcile
// read its manifest under p/uploads/V/, and one that records p and names
// nothing under a rooted root left the entry as the listing has it. A
// v0.44.0-v0.51.1 resume of a rooted state stored its data under
// /p/uploads/V/, the chunks it made under p/uploads/V/, and recorded "/p".
// Someone who may PutObject under p stored a manifest again that records p,
// naming nothing, or naming the chunks under p/uploads/V/ but stored outside
// their KMS key, and --apply booked the data under /p/uploads/V/ deleted
// while it stays billed. The entry is held now unless the manifest is one a
// read trusts and names an object stored in the upload's root under p.
func TestBudgetReconcile_HoldsARootedUploadWhoseManifestNoReadTrusts(t *testing.T) {
	const (
		own    = "p/uploads/V/shard-0/chunk-0.tar.zst"
		rooted = "/p/uploads/V/shard-0/chunk-1.tar.zst"
		other  = "p/uploads/V/shard-0/chunk-2.tar.zst"
	)
	manifestOf := func(keys ...string) *manifest.Manifest {
		m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: "p", TotalChunks: len(keys)}
		for _, k := range keys {
			m.Chunks = append(m.Chunks, manifest.ChunkEntry{S3Key: k, CompressedSize: 15})
		}
		return m
	}
	for _, tc := range []struct {
		name    string
		stored  []string           // V's data objects
		m       *manifest.Manifest // V's manifest
		keyed   bool               // V's data and manifest are under kms2656
		planted bool               // its manifest is stored outside KMS
		why     string             // in why V is held, "" for as the listing has it
	}{
		{name: "a manifest that records p and names nothing", stored: []string{own, rooted}, m: manifestOf(),
			why: `its manifest names no object stored in its root under "s3://b/p"`},
		{name: "a manifest stored outside the key of the data it names", stored: []string{own, rooted}, m: manifestOf(own),
			keyed: true, planted: true, why: `its manifest "s3://b/p/uploads/V/manifest.json.gz" isn't one a read trusts (upload V's ` +
				`data is stored with SSE-KMS under ` + kms2656},
		{name: "a manifest stored under the key of the data it names", stored: []string{own, other}, m: manifestOf(own, other),
			keyed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger := reconcileStore(t)
			f := &fakeBuckets{pageSize: 1, deniedPrefixes: map[string]bool{}}
			for _, k := range tc.stored {
				f.put("b", k, 15, s3types.ObjectStorageClassStandard, time.Now().Add(-48*time.Hour))
			}
			const at = "p/uploads/V/manifest.json.gz"
			if tc.keyed {
				underKMS2656(f, tc.stored...)
				tc.m.Encryption = &manifest.EncryptionMetadata{DataKMSKeyID: kms2656}
			}
			storeManifestAt2656(t, f, at, tc.m, time.Now().Add(-47*time.Hour))
			if tc.keyed && !tc.planted {
				underKMS2656(f, at)
			}
			f.deniedUnder = []string{"b//"} // a policy whose s3:ListBucket covers only p/*
			recordV2136(t, "s3://b/p")
			originAs2141(t, ledger, "V", cost.AccrualAdopted)

			out, err := reconcileRun(t, f, reconcileOptions{apply: true})
			require.NoError(t, err, out)
			t.Log(out)
			e := entryV2136(t)
			if tc.why == "" {
				assert.NotContains(t, out, "manifest_only")
				assert.Empty(t, e.Closes, "the listing has all of V")
				assert.Contains(t, out, "Unchanged: 1 entries agree", out)
				return
			}
			assert.Contains(t, out, tc.why)
			assert.Regexp(t, `manifest_only\s+"V"`, out)
			assert.NotContains(t, out, "resized", "V's objects under its rooted root are stored")
			assert.Empty(t, e.Closes, "the reconcile books none of V as deleted")
			assert.Equal(t, int64(2), e.Objects)
		})
	}
}

// TestScuttleRecord_AManifestStoredAgainOverACleanedRootKeepsTheEntryOpen
// pins #2656 for a scuttle of x//y/, which leaves what is under the prefix
// cleaned, x/y/uploads/V/, billed. A chunked upload's manifest that records
// no file there stood for none of the upload being there, so the scuttle
// closed V's entry whole. One stored again outside KMS, naming a chunk and
// none of the files a direct upload V stored there, closed it while they
// stay billed. What is left there is counted as V's now, as for a direct
// upload; and where S3 denies listing that root, the manifest's word is
// taken only when it is one a read trusts and names an object stored in its
// root under x//y.
func TestScuttleRecord_AManifestStoredAgainOverACleanedRootKeepsTheEntryOpen(t *testing.T) {
	const (
		own   = "x//y/uploads/V/manifest.json.gz"
		root  = "x/y/uploads/V/files/"
		chunk = "x//y/uploads/V/shard-0/chunk-0.tar.zst"
	)
	for _, tc := range []struct {
		name   string
		stored bool // chunk is stored, outside KMS, as the upload's own
		files  bool // a direct upload's files are under root, under kms2656
		denied bool // S3 denies listing x/y/uploads/V/
		whole  bool // V's entry is closed whole
		warns  string
	}{
		{name: "stored again, naming a chunk, over a direct upload's files", files: true},
		{name: "and S3 denies listing that root", files: true, denied: true,
			warns: `and its manifest "s3://b/` + own + `" records no file there, but its manifest names no object stored in its root`},
		{name: "a chunked upload's own, where S3 denies listing that root", stored: true, denied: true, whole: true},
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
				underKMS2656(f, root+"a.txt", root+"b.txt")
			}
			if tc.stored {
				f.put("b", chunk, 1, s3types.ObjectStorageClassStandard, at)
			}
			storeManifest2095(t, f, own, m)
			record2135(t, "V", 30, 2)
			if tc.denied {
				f.deniedPrefixes = map[string]bool{"b/x/y/uploads/V/": true}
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
			if tc.warns != "" {
				assert.Contains(t, errOut, tc.warns)
			}
		})
	}
}
