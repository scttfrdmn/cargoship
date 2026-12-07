//go:build integration

package cmd

import (
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRunOneSync_LostFileNextToAStrayObjectIsNotARewrite pins #1758's round-3
// review. A cached parent whose data the cache names was gone counted as
// rewritten, and was built on, as soon as anything the cache doesn't name
// was stored under its root. A direct upload's lost file next to a stray
// .DS_Store, or a zero-byte folder marker, was taken for a balance, so the
// cycle recorded the lost file as stored. A balance only vacates chunks and
// stores chunk-rebalance-N chunks in their place, so anything else is
// #1638's lost data: the cycle uploads a full version.
func TestRunOneSync_LostFileNextToAStrayObjectIsNotARewrite(t *testing.T) {
	for name, stray := range map[string]string{"a .DS_Store": ".DS_Store", "a folder marker": "files/"} {
		t.Run(name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			want := map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"}
			src := writeSourceTree(t, want)
			p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
			first, err := runOneSync(ctx, p)
			require.NoError(t, err)
			v1 := first.Result.UploadID
			stored, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, v1)
			require.NoError(t, err)
			require.Empty(t, stored.Chunks, "a direct upload: one object per file")

			dropUploadData(t, e, p.prefix, v1, "a.txt")
			_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
				Key: aws.String(manifest.UploadsPrefix(p.prefix) + v1 + "/" + stray), Body: strings.NewReader("")})
			require.NoError(t, err)

			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			t.Logf("parent warning: %s", res.ParentWarning)
			require.False(t, res.NoChanges, "a.txt, which the cache says is stored, is gone")
			assert.Contains(t, res.ParentWarning, "missing")
			assert.NotContains(t, res.ParentWarning, "rewritten")
			vs := deletionTestVersions(t, e, p.prefix)
			require.Len(t, vs, 2)
			assert.Empty(t, vs[1].PreviousManifestID, "the new version must not chain to %s", v1)
			assert.Equal(t, manifest.SyncTypeFull, vs[1].SyncType)
			assertDatasetRestores(t, e, p.prefix, want)
		})
	}
}
