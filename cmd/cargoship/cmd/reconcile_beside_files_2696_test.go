package cmd

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestSweptKept_NoFilesRootJudgesNothing pins the #2764 review's second
// round, finding 3. manifest.CleanedFilesRoot is "" for an upload ID no
// root's segment can be, such as ".", and every key has the prefix "", so
// each object took the path of one in files/ with an odd segment: a LIST
// of its roots each, and a warning of a stray that isn't one. With no
// files/ root, nothing is judged, as before #2696.
func TestSweptKept_NoFilesRootJudgesNothing(t *testing.T) {
	f := &fakeBuckets{pageSize: 1000}
	for _, k := range []string{"x/y/uploads/./a.txt", "x/y/uploads/./files/b.txt", "x/y/uploads/./d/uploads/B/c.txt"} {
		f.put("b", k, 3, s3types.ObjectStorageClassStandard, cleanedAt)
	}
	k := sweptKept{stored: manifest.NewStoredUploads(f, "b"), root: manifest.CleanedFilesRoot("x//y", ".")}
	require.Empty(t, k.root, "an ID no root's segment can be")
	for _, o := range f.objects["b"] {
		assert.False(t, k.counts(context.Background(), o), "%s", aws.ToString(o.Key))
	}
	assert.Empty(t, f.listed, "no check of an object's roots")
	why, err := k.why("b")
	require.NoError(t, err)
	assert.Empty(t, why)
	assert.Empty(t, k.remedy())
}
