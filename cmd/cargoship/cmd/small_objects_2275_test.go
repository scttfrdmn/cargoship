package cmd

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// mixedSizes2275 is 40 sizes of 4 KB and 4 of 1 MiB: a mix the average
// object size, 97 KB, bills at 44 × 128 KB in STANDARD_IA, where S3 bills
// 40 × 128 KB and 4 × 1 MiB.
func mixedSizes2275() []int64 {
	var sizes []int64
	for range 40 {
		sizes = append(sizes, 4<<10)
	}
	for range 4 {
		sizes = append(sizes, 1<<20)
	}
	return sizes
}

// assertMonthBilledEach checks that a calendar month of en, the one after
// its start, costs what S3 bills its objects of sizes at in STANDARD_IA:
// each at no less than 128 KB.
func assertMonthBilledEach(t *testing.T, en cost.AccrualEntry, sizes []int64) {
	t.Helper()
	var billed int64
	for _, s := range sizes {
		billed += max(s, pricingfallback.SmallObjectBytes)
	}
	start := en.Start.UTC()
	from := time.Date(start.Year(), start.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	got := en.Cost(from, from.AddDate(0, 1, 0)).Storage
	gb := float64(billed) / (1 << 30)
	assert.InDelta(t, gb*en.Rate.List, got.ListCost, 1e-12, "a month of %d objects, each billed at least 128 KB", len(sizes))
	assert.InDelta(t, gb*en.Rate.Net, got.NetCost, 1e-12)
}

// TestRecordFoundCompleted_RecordsEachObjectAtTheClassMinimum pins #2275
// for the records made from an upload's final manifest (recordFoundCompleted,
// and recordCompleted, which calls it): an upload a run found stored, which
// nothing recorded (#1934). The manifest names each data object, a direct
// upload's files at their sizes and a chunked one's chunks at what S3 stores
// of each, where it proves that, but the record was priced on their average
// size. It counts the objects under 128 KB now, and a month of its entry
// costs what S3 bills each. One whose manifest doesn't prove a chunk's size
// stays on the average.
func TestRecordFoundCompleted_RecordsEachObjectAtTheClassMinimum(t *testing.T) {
	direct := func() (*manifest.Manifest, []int64) {
		m := &manifest.Manifest{Version: "2.1"}
		sizes := mixedSizes2275()
		for i, s := range sizes {
			m.Files = append(m.Files, manifest.FileEntry{Path: fmt.Sprintf("f%02d", i), Size: s,
				S3Key: fmt.Sprintf("p/uploads/u/files/f%02d", i)})
		}
		// A duplicate of the first file, stored at its key: one object.
		m.Files = append(m.Files, manifest.FileEntry{Path: "dup", Size: sizes[0], S3Key: m.Files[0].S3Key})
		return m, sizes
	}
	chunked := func(proven bool) (*manifest.Manifest, []int64) {
		sizes := []int64{178, 12 << 20, 178}
		m := &manifest.Manifest{Version: "2.1", TotalChunks: len(sizes)}
		for i, s := range sizes {
			c := manifest.ChunkEntry{ID: i, S3Key: fmt.Sprintf("p/uploads/u/shard-0/chunk-%d.tar.zst", i), CompressedSize: s}
			if proven || i > 0 {
				c.Checksum = fmt.Sprintf("sha256:%02d", i)
			}
			m.Chunks = append(m.Chunks, c)
			m.Files = append(m.Files, manifest.FileEntry{Path: fmt.Sprintf("f%d", i), Size: 2 * s, ChunkID: i})
		}
		return m, sizes
	}
	for _, tc := range []struct {
		name  string
		m     func() (*manifest.Manifest, []int64)
		small bool // whether the record knows each object's size
	}{
		{"a direct upload", direct, true},
		{"a chunked upload", func() (*manifest.Manifest, []int64) { return chunked(true) }, true},
		{"a chunk's size unproven", func() (*manifest.Manifest, []int64) { return chunked(false) }, false},
		// #2275 review: a chunk the manifest counts (TotalChunks) but doesn't
		// list, whose size it doesn't give.
		{"a chunk it doesn't list", func() (*manifest.Manifest, []int64) {
			m, sizes := chunked(true)
			m.TotalChunks++
			return m, append(sizes, 0)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			id := fmt.Sprintf("20261215-%016x", time.Now().UnixNano())
			m, sizes := tc.m()
			require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, StorageClass: "STANDARD_IA",
				Settings: &resume.UploadSettings{ProjectID: "p"}}))
			t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })

			var warn strings.Builder
			recordFoundCompleted(context.Background(), &warn, nil, id, func() (*manifest.Manifest, error) { return m, nil },
				completedCost{region: "us-east-1", location: "s3://b/p"})

			entries := accrualEntryOf(t, id)
			require.Len(t, entries, 1, warn.String())
			en := entries[0]
			assert.Equal(t, cargoconfig.StorageClassStandardIA, en.Class)
			assert.Equal(t, int64(len(sizes)), en.Objects)
			if !tc.small {
				assert.Nil(t, en.Small, "an object whose size isn't known: billed on the average")
				return
			}
			if assert.NotNil(t, en.Small, "the record counts the objects under 128 KB") {
				assert.Equal(t, pricingfallback.SmallObjectsOf(sizes...), *en.Small)
			}
			assertMonthBilledEach(t, en, sizes)
		})
	}
}

// TestBudgetReconcile_OpensEachObjectAtTheClassMinimum pins #2275 for the
// entries `budget reconcile` opens from a listing, which gives each object's
// size: an upload's data it adopts, and its data in a class none of its
// entries is in. Each was priced on the objects' average size, which bills
// a mix of small and large objects in STANDARD_IA low. An entry opened for
// a class's whole data as listed counts its objects under 128 KB now, and a
// month of it costs what S3 bills each.
func TestBudgetReconcile_OpensEachObjectAtTheClassMinimum(t *testing.T) {
	put := func(f *fakeBuckets, upload string) []int64 {
		at := time.Now().Add(-time.Hour)
		sizes := mixedSizes2275()
		for i, s := range sizes {
			f.put("b", fmt.Sprintf("p/uploads/%s/files/f%02d", upload, i), s, s3types.ObjectStorageClassStandardIa, at)
		}
		f.put("b", "p/uploads/"+upload+"/manifest.json.gz", 300, s3types.ObjectStorageClassStandard, at)
		return sizes
	}
	for _, tc := range []struct {
		name   string
		record bool // the upload's chunks are recorded in STANDARD
	}{
		{"an adopted upload", false},
		{"a class none of its entries is in", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			f := &fakeBuckets{pageSize: 1000}
			sizes := put(f, "up-s")
			if tc.record {
				recordUpload(t, "p", "up-s", cargoconfig.StorageClassStandard, 1000, 2)
				at := time.Now().Add(-time.Hour)
				f.put("b", "p/uploads/up-s/shard-0/chunk-0.tar.zst", 500, s3types.ObjectStorageClassStandard, at)
				f.put("b", "p/uploads/up-s/shard-1/chunk-1.tar.zst", 500, s3types.ObjectStorageClassStandard, at)
			}
			out, err := reconcileRun(t, f, reconcileOptions{project: "p", locations: []string{"s3://b/p"}, adopt: true, apply: true})
			require.NoError(t, err, out)
			var en *cost.AccrualEntry
			for _, x := range accrualEntryOf(t, "up-s") {
				if x.Class == cargoconfig.StorageClassStandardIA {
					en = &x
				}
			}
			require.NotNil(t, en, "an entry of its data in STANDARD_IA: %s", out)
			assert.Equal(t, cost.AccrualReconciled, en.Origin)
			assert.Equal(t, int64(len(sizes)), en.Objects)
			if assert.NotNil(t, en.Small, "the entry counts the objects under 128 KB") {
				assert.Equal(t, pricingfallback.SmallObjectsOf(sizes...), *en.Small)
			}
			assertMonthBilledEach(t, *en, sizes)
		})
	}
}

// TestPlusDeleted pins how a resume's record adds the small objects of what
// its run deleted to a class's (#2275): a class with nothing else in it
// takes them, one with its own known adds them, and the class is billed on
// its average where either isn't known, or it is priced raw.
func TestPlusDeleted(t *testing.T) {
	own := &pricingfallback.SmallObjects{Objects: 2, Bytes: 10}
	deleted := &pricingfallback.SmallObjects{Objects: 3, Bytes: 30}
	for _, tc := range []struct {
		name            string
		own, deleted    *pricingfallback.SmallObjects
		fresh, measured bool
		want            *pricingfallback.SmallObjects
	}{
		{"a class with nothing else", nil, deleted, true, true, deleted},
		{"a class whose own are known", own, deleted, false, true, &pricingfallback.SmallObjects{Objects: 5, Bytes: 40}},
		{"a class whose own aren't", nil, deleted, false, true, nil},
		{"what was deleted, not known", own, nil, false, true, nil},
		{"a class priced raw", own, deleted, false, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, plusDeleted(tc.own, tc.fresh, tc.measured, tc.deleted))
		})
	}
}

// TestHoldCleanedRoots_CountsNoneOfAHeldUploadsSmallObjects pins #2275 at
// holdCleanedRoots' refusal (#2136), as TestListReconcileLocation's do at
// addCleanedFiles'. An upload under x//y whose manifest isn't listed there,
// and whose root under the prefix cleaned holds objects but no manifest of
// it, is held unmeasured, its Data and Rebalance dropped. Its Small was
// kept, so the listing counted small objects of data it counts none of
// (withoutSmall's invariant). It is dropped with them.
func TestHoldCleanedRoots_CountsNoneOfAHeldUploadsSmallObjects(t *testing.T) {
	at := time.Now().Add(-time.Hour)
	f := &fakeBuckets{pageSize: 1}
	f.put("b", "x/y/uploads/V/files/a.txt", 10, s3types.ObjectStorageClassStandard, at)
	var u cost.ListedUpload
	addListedData(&u, s3types.Object{Key: aws.String("x//y/uploads/V/shard-0/chunk-0.tar.zst"), Size: aws.Int64(7),
		StorageClass: s3types.ObjectStorageClassStandardIa})
	require.NotEmpty(t, u.Small, "the listing counted its small objects")
	uploads := map[string]cost.ListedUpload{"V": u}

	missing, err := holdCleanedRoots(context.Background(), f, "b", "x//y", []string{"V"}, nil, uploads)
	require.NoError(t, err)
	require.False(t, missing)
	held := uploads["V"]
	require.NotEmpty(t, held.Unmeasured, "held unmeasured")
	assert.Nil(t, held.Data)
	assert.Nil(t, held.Small, "no small objects of data it counts none of")
	assert.Equal(t, map[string]cost.ListedUpload{"V": held}, withoutSmall(t, uploads))
}
