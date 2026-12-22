package cmd

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestListReconcileLocation_KeepsANestedUploadsObjectsCountedInTheOuterOnes
// pins the lister's half of #2729. The outer upload's root under s3://b/nest
// holds its own chunk, a chunk and a partial manifest of an upload stored
// inside it that no entry claims yet, as one still storing them leaves, and
// a direct upload's file of the outer upload's own under a source directory
// named uploads/. All four are counted in the outer upload's data; the
// nested upload's two are kept in its Within too, as listed, so a run with
// --apply records that its entry counted them (cost.ListingMeasure). The
// file isn't: it is under such a root's name, but no upload stores it there.
func TestListReconcileLocation_KeepsANestedUploadsObjectsCountedInTheOuterOnes(t *testing.T) {
	const ia, std = s3types.ObjectStorageClassStandardIa, s3types.ObjectStorageClassStandard
	at := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	f := &fakeBuckets{pageSize: 2}
	storeOuter2694(f, 1, at)
	chunk := nested2687 + "/uploads/" + inner2687 + "/shard-0/chunk-0.tar.zst"
	partial := nested2687 + "/uploads/" + inner2687 + "/manifest.partial.json"
	f.put("b", chunk, 200, ia, at.Add(time.Hour))
	f.put("b", partial, 30, std, at.Add(time.Hour))
	f.put("b", "nest/uploads/"+outer2687+"/files/site/uploads/2026/photo.jpg", 40, std, at)
	for i := range f.objects["b"] {
		o := &f.objects["b"][i]
		o.ETag = aws.String(`"` + aws.ToString(o.Key) + `"`)
	}

	got, missing, err := listReconcileLocation(context.Background(), f, "b", "nest", nil)
	require.NoError(t, err)
	require.False(t, missing)
	u := got[outer2687]
	assert.Equal(t, cost.ListedClass{Bytes: 300, Objects: 2}, withoutDates(u.Data["STANDARD_IA"]),
		"the nested chunk is counted in the outer upload's")
	assert.Equal(t, cost.ListedClass{Bytes: 70, Objects: 2}, withoutDates(u.Data["STANDARD"]), "so are its partial manifest and the file")
	location := "s3://b/" + nested2687
	assert.ElementsMatch(t, []cost.ListedNested{
		{Upload: inner2687, Location: location, Class: "STANDARD_IA", Bytes: 200,
			Object: cost.ObjectIdentity(chunk, `"`+chunk+`"`, 200, at.Add(time.Hour))},
		{Upload: inner2687, Location: location, Class: "STANDARD", Bytes: 30,
			Object: cost.ObjectIdentity(partial, `"`+partial+`"`, 30, at.Add(time.Hour))},
	}, u.Within)
	assert.Empty(t, u.Nested)
}

// withoutDates is c without its LastModified bounds.
func withoutDates(c cost.ListedClass) cost.ListedClass {
	c.Oldest, c.Newest = time.Time{}, time.Time{}
	return c
}
