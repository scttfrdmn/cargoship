package cmd

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sizedLister lists objects, each key with its size, under a listing's
// prefix. folds makes it a store that folds "//" into "/", as some
// S3-compatible stores do, so a prefix with "//" lists the objects under the
// one without.
type sizedLister struct {
	objects map[string]int64
	folds   bool
}

func (l sizedLister) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	prefix := aws.ToString(in.Prefix)
	if l.folds {
		prefix = strings.ReplaceAll(prefix, "//", "/")
	}
	out := &s3.ListObjectsV2Output{}
	for k, size := range l.objects {
		if strings.HasPrefix(k, prefix) {
			out.Contents = append(out.Contents, types.Object{Key: aws.String(k), Size: aws.Int64(size)})
		}
	}
	slices.SortFunc(out.Contents, func(a, b types.Object) int { return strings.Compare(aws.ToString(a.Key), aws.ToString(b.Key)) })
	return out, nil
}

// TestUploadRootHeld_ListsEachObjectOnce pins #2050 review round 1 (Low 1).
// uploadRootHeld lists an upload's current root and its pre-#1012 one
// (<prefix>//uploads/<id>/). A store that folds "//" lists the same objects
// under both, and each was counted, named and recorded twice. Objects under
// both roots of a store that keeps them apart are each listed.
func TestUploadRootHeld_ListsEachObjectOnce(t *testing.T) {
	const id = "20261208-0000000000000001"
	tests := []struct {
		name    string
		lister  sizedLister
		want    []string
		wantSum int64
	}{
		{
			name: "a store that folds // lists the objects under both roots",
			lister: sizedLister{folds: true, objects: map[string]int64{
				"p/uploads/" + id + "/a.tar.zst": 15,
				"p/uploads/" + id + "/b.tar.zst": 25,
			}},
			want:    []string{"p/uploads/" + id + "/a.tar.zst", "p/uploads/" + id + "/b.tar.zst"},
			wantSum: 40,
		},
		{
			name: "a store that keeps them apart lists each root's own",
			lister: sizedLister{objects: map[string]int64{
				"p/uploads/" + id + "/a.tar.zst":  15,
				"p//uploads/" + id + "/b.tar.zst": 25,
				"p/uploads/other/c.tar.zst":       99,
			}},
			want:    []string{"p//uploads/" + id + "/b.tar.zst", "p/uploads/" + id + "/a.tar.zst"},
			wantSum: 40,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			held, err := uploadRootHeld(context.Background(), tt.lister, "b", "p", id)
			require.NoError(t, err)
			keys := make([]string, len(held))
			for i, o := range held {
				keys[i] = o.key
			}
			assert.Equal(t, tt.want, keys)
			assert.Equal(t, tt.wantSum, heldBytes(held))
			assert.Len(t, heldUsage(held, "STANDARD", "s3://b/p"), 1)
			assert.Equal(t, int64(len(tt.want)), heldUsage(held, "STANDARD", "s3://b/p")[0].Objects,
				"the ledger records each object once")
		})
	}
}
