package cmd

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// smallOf is the small objects of sizes.
func smallOf(sizes ...int64) *pricingfallback.SmallObjects {
	s := pricingfallback.SmallObjectsOf(sizes...)
	return &s
}

// TestUploadClassUsage_RecordsTheSmallObjects pins #2198 for the record of
// an upload: each class it records carries the objects under 128 KB the run
// stored there, where the run knows each one's size, so the ledger bills
// each at the class's minimum. Where it doesn't, none, and the ledger bills
// the class on its average object size, as before.
func TestUploadClassUsage_RecordsTheSmallObjects(t *testing.T) {
	ia, it := types.StorageClassStandardIa, types.StorageClassIntelligentTiering
	direct := func(by map[types.StorageClass]pipeline.ClassTotal, small map[types.StorageClass]pipeline.SmallTotal) *pipeline.Result {
		r := &pipeline.Result{DirectUpload: true, StoredByClass: by, SmallByClass: small}
		for _, c := range by {
			r.TotalFiles += c.Objects
		}
		return r
	}
	sized := func(sizes ...int64) pipeline.SmallTotal {
		return pipeline.SmallTotal{Sized: int64(len(sizes)), Small: pricingfallback.SmallObjectsOf(sizes...)}
	}
	for _, tc := range []struct {
		name   string
		class  string
		result *pipeline.Result
		stored int64
		want   []*pricingfallback.SmallObjects // each entry's, in order
	}{
		{"one class", "STANDARD_IA", direct(map[types.StorageClass]pipeline.ClassTotal{ia: {Bytes: 1069056, Stored: 1069056, Objects: 3}},
			map[types.StorageClass]pipeline.SmallTotal{ia: sized(4096, 16384, 1<<20)}), 1069056,
			[]*pricingfallback.SmallObjects{smallOf(4096, 16384)}},
		{"one class, recorded at another stored size", "STANDARD_IA", direct(map[types.StorageClass]pipeline.ClassTotal{ia: {Bytes: 1069056, Stored: 1069056, Objects: 3}},
			map[types.StorageClass]pipeline.SmallTotal{ia: sized(4096, 16384, 1<<20)}), 2000000,
			[]*pricingfallback.SmallObjects{nil}},
		{"one class, its stored size not known", "STANDARD_IA", direct(map[types.StorageClass]pipeline.ClassTotal{ia: {Bytes: 1069056, Stored: 1069056, Objects: 3}},
			map[types.StorageClass]pipeline.SmallTotal{ia: sized(4096, 16384, 1<<20)}), 0,
			[]*pricingfallback.SmallObjects{nil}},
		{"each --auto-tier class", "STANDARD", direct(map[types.StorageClass]pipeline.ClassTotal{
			ia: {Bytes: 1052672, Stored: 1052672, Objects: 2}, it: {Bytes: 8192, Stored: 8192, Objects: 1}},
			map[types.StorageClass]pipeline.SmallTotal{ia: sized(4096, 1<<20), it: sized(8192)}), 1060864,
			[]*pricingfallback.SmallObjects{smallOf(8192), smallOf(4096)}},
		{"an --auto-tier class not each sized", "STANDARD", direct(map[types.StorageClass]pipeline.ClassTotal{
			ia: {Bytes: 1052672, Stored: 1052672, Objects: 2}, it: {Bytes: 8192, Stored: 8192, Objects: 1}},
			map[types.StorageClass]pipeline.SmallTotal{it: sized(8192)}), 1060864,
			[]*pricingfallback.SmallObjects{smallOf(8192), nil}},
		{"sizes not known", "STANDARD_IA", direct(map[types.StorageClass]pipeline.ClassTotal{ia: {Bytes: 100, Stored: 100, Objects: 3}}, nil), 100,
			[]*pricingfallback.SmallObjects{nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usage := uploadClassUsage(tc.class, tc.result, tc.stored, tc.stored)
			got := make([]*pricingfallback.SmallObjects, 0, len(usage))
			for _, u := range usage {
				got = append(got, u.Small)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestHeldUsage_RecordsTheSmallObjects pins #2198 for the record of what a
// refused run left: the listing gives each object's size, so each class's
// objects under 128 KB are known.
func TestHeldUsage_RecordsTheSmallObjects(t *testing.T) {
	got := heldUsage([]rootObject{
		{key: "a", bytes: 4096, class: "STANDARD_IA"}, {key: "b", bytes: 1 << 20, class: "STANDARD_IA"},
		{key: "c", bytes: 200 << 10}, {key: "d", bytes: 0},
	}, "GLACIER_IR", "s3://b/p")
	assert.Equal(t, []cost.ClassUsage{
		{StorageClass: cargoconfig.StorageClassGlacierIR, SizeBytes: 200 << 10, StoredBytes: 200 << 10, Objects: 2,
			Small: smallOf(200<<10, 0), Location: "s3://b/p"},
		{StorageClass: cargoconfig.StorageClassStandardIA, SizeBytes: 4096 + 1<<20, StoredBytes: 4096 + 1<<20, Objects: 2,
			Small: smallOf(4096, 1<<20), Location: "s3://b/p"},
	}, got)
}

// TestBudgetLoad_SmallObjects pins #2198 for the gate: a direct upload's
// load carries its files' objects under 128 KB, which the gate prices each
// at the class's minimum; a chunked one's doesn't, and one that doesn't fit
// the load is dropped.
func TestBudgetLoad_SmallObjects(t *testing.T) {
	files := []manifest.FileInfo{{Path: "a", Size: 4096}, {Path: "b", Size: 1 << 20}, {Path: "c", Size: 0}}
	assert.Equal(t, smallOf(4096, 1<<20, 0), smallFiles(3, files), "direct: a file an object")
	assert.Nil(t, smallFiles(0, files), "chunked: the chunks' sizes aren't known")

	l := budgetLoad{objects: 3, small: smallFiles(3, files)}
	assert.Equal(t, smallOf(4096, 0), l.smallObjects(4096+1<<20))
	assert.NotSame(t, l.small, l.smallObjects(4096+1<<20), "a copy")
	assert.Nil(t, l.smallObjects(4000), "more small bytes than the load's")
	l.objects = 1
	assert.Nil(t, l.smallObjects(4096+1<<20), "more small objects than the load's")
	assert.Nil(t, budgetLoad{objects: 3}.smallObjects(1<<20), "not known")
}
