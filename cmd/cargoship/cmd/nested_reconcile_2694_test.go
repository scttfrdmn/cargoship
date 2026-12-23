package cmd

import (
	"context"
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestListReconcileLocation_ANestedUploadsObjectsAreItsOwn pins #2694. An
// upload stored under another upload's root, at <prefix>/uploads/<A>/nested,
// has its objects at keys whose outermost upload is A, and the listing of
// A's location took them for A's: A's chunk count took the inner upload's
// chunk, and its STANDARD data the inner upload's manifest, while the inner
// upload's entry counted them too. Where the inner upload's open entry
// records its location, they are its own, as the record of a deletion takes
// them (#2687), and the listing of the outer location leaves them out.
func TestListReconcileLocation_ANestedUploadsObjectsAreItsOwn(t *testing.T) {
	written := time.Now().Add(-time.Hour)
	const ia = s3types.ObjectStorageClassStandardIa
	innerRoot := nested2687 + "/uploads/" + inner2687 + "/"
	for _, tc := range []struct {
		name    string
		innerAt string
		// outer is what the listing of nest counts of the outer upload, by
		// class: objects.
		outer map[string]int64
	}{
		{"its entry records its location", cost.UploadLocation("b", nested2687), map[string]int64{string(ia): 1}},
		// #1941 review r3: a mirror's entry is where the bucket it mirrors
		// stores it, so the objects stay the outer upload's.
		{"its entry records another location", cost.UploadLocation("b", "elsewhere"),
			map[string]int64{string(ia): 2, "STANDARD": 1}},
		{"its entry records another bucket", cost.UploadLocation("other", nested2687),
			map[string]int64{string(ia): 2, "STANDARD": 1}},
		{"its entry records no location", "", map[string]int64{string(ia): 2, "STANDARD": 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeBuckets{pageSize: 1000}
			f.put("b", "nest/uploads/"+outer2687+"/shard-0/chunk-0.tar.zst", 100, ia, written)
			f.put("b", "nest/uploads/"+outer2687+"/manifest.json.gz", 10, s3types.ObjectStorageClassStandard, written)
			f.put("b", innerRoot+"shard-0/chunk-0.tar.zst", 200, ia, written)
			f.put("b", innerRoot+"manifest.json.gz", 20, s3types.ObjectStorageClassStandard, written)
			located := locatedOpenEntries(nestedLedger2687(tc.innerAt), "b")

			uploads, _, _, missing, err := listReconcileLocationCounting(context.Background(), f, "b", "nest", located, nil, nil, nil, nil, nil)
			require.NoError(t, err)
			require.False(t, missing)
			got := map[string]int64{}
			for class, d := range uploads[outer2687].Data {
				got[class] = d.Objects
			}
			assert.Equal(t, tc.outer, got, "what the listing of nest counts of the outer upload")
			assert.True(t, uploads[outer2687].Manifest, "the outer upload's own manifest")
			assert.NotContains(t, uploads, inner2687, "the listing of nest finds no upload under its own uploads/ but the outer one")

			uploads, _, _, _, err = listReconcileLocationCounting(context.Background(), f, "b", nested2687, located, nil, nil, nil, nil, nil)
			require.NoError(t, err)
			inner := uploads[inner2687]
			assert.Equal(t, int64(1), inner.Data[string(ia)].Objects, "the listing of its own location counts the inner upload's chunk")
			assert.True(t, inner.Manifest, "and finds its manifest")
		})
	}
}
