package pipeline

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// TestResult_SmallObjectsIn pins #2198: a run's result says, of each class
// it stored in, the objects under 128 KB, where it knows each object's size,
// so the budget bills each at the class's minimum. Where it doesn't, nil:
// the budget bills the class on its objects' average size, as before.
func TestResult_SmallObjectsIn(t *testing.T) {
	ia, std := types.StorageClassStandardIa, types.StorageClassStandard
	result := func(jobs ...func(j *Job)) *Result {
		r := &Result{}
		for _, add := range jobs {
			j := &Job{}
			add(j)
			r.addStoredByClass(j)
			r.addSmallByClass(j)
		}
		r.DirectUpload = true
		for _, c := range r.StoredByClass {
			r.TotalFiles += c.Objects
		}
		return r
	}
	direct := func(class types.StorageClass, sizes ...int64) func(j *Job) {
		return func(j *Job) {
			for _, s := range sizes {
				j.addStored(class, s, s, 1)
			}
		}
	}
	small := func(sizes ...int64) *pricingfallback.SmallObjects {
		s := pricingfallback.SmallObjectsOf(sizes...)
		return &s
	}

	for _, tc := range []struct {
		name      string
		r         *Result
		class     types.StorageClass
		want, all *pricingfallback.SmallObjects
	}{
		{"direct files of mixed sizes, over jobs", result(direct(ia, 4096, 200<<10), direct(ia, 1<<20, 0)), ia,
			small(4096, 200<<10, 1<<20, 0), small(4096, 200<<10, 1<<20, 0)},
		{"none under 128 KB", result(direct(ia, 1<<20, 2<<20)), ia, small(), small()},
		{"each class its own", result(direct(ia, 4096), direct(std, 8192, 1<<20)), std, small(8192), small(4096, 8192)},
		{"a class it didn't store in", result(direct(ia, 4096)), std, nil, small(4096)},
		{"an object whose size is an estimate", result(direct(ia, 4096), func(j *Job) {
			j.addTotal(ia, ClassTotal{Bytes: 5000, Stored: 5000, Objects: 1, Estimated: true})
		}), ia, nil, nil},
		{"objects counted together, not each", result(direct(ia, 4096), func(j *Job) {
			j.addTotal(ia, ClassTotal{Bytes: 9000, Stored: 9000, Objects: 2})
		}), ia, nil, nil},
		{"an object Result.Undeleted counts", func() *Result {
			r := result(direct(ia, 4096))
			(&Pipeline{undeleted: map[types.StorageClass]ClassTotal{ia: {Bytes: 100, Stored: 100, Objects: 1}}}).addUndeleted(r)
			return r
		}(), ia, nil, nil},
		{"files a direct resume found stored, which no class counts", func() *Result {
			r := result(direct(ia, 4096))
			r.TotalFiles += 3
			return r
		}(), ia, small(4096), nil},
		{"nothing stored", &Result{}, ia, nil, nil},
		{"no result", nil, ia, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.r.SmallObjectsIn(tc.class))
			assert.Equal(t, tc.all, tc.r.SmallObjects(), "every class, summed")
		})
	}
}
