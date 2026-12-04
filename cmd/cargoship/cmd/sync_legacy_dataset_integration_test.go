//go:build integration

package cmd

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// failReadsAfter returns a client for the emulator whose GetObject of key
// fails, as a throttled read does, after the first n.
func failReadsAfter(e *uploadEmulator, key string, n int) *s3.Client {
	var mu sync.Mutex
	reads := 0
	fail := middleware.InitializeMiddlewareFunc("failReadsAfter", func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if get, ok := in.Parameters.(*s3.GetObjectInput); ok && awsmiddleware.GetOperationName(ctx) == "GetObject" && aws.ToString(get.Key) == key {
			mu.Lock()
			reads++
			over := reads > n
			mu.Unlock()
			if over {
				return middleware.InitializeOutput{}, middleware.Metadata{}, &smithy.GenericAPIError{Code: "SlowDown", Message: "Please reduce your request rate."}
			}
		}
		return next.HandleInitialize(ctx, in)
	})
	return s3.New(e.s3.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error { return st.Initialize.Add(fail, middleware.After) })
	})
}

// TestRunOneSync_LegacyChainKeepsItsDataset pins #1455: a chain written before
// dataset versioning (#521) records no dataset ID, and NextVersion derived it
// by fetching the chain again after sync had resolved it. When that fetch
// failed (throttling, a network blip), it fell back to the head's own upload
// ID, and the new version started a dataset of its own: `restore --dataset-id`
// of the original returned the old HEAD, and prune saw two datasets.
func TestRunOneSync_LegacyChainKeepsItsDataset(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	p := syncRunParams{s3Client: e.s3, bucket: e.bucket, prefix: "legacy1455", sourcePath: abs, region: testRegion,
		storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin"}
	_, err = runOneSync(ctx, p)
	require.NoError(t, err)
	touchFile(t, src, "a.txt", "cargoship-test a, v2\n", time.Now().Add(-time.Hour))
	_, err = runOneSync(ctx, p)
	require.NoError(t, err)

	// Make it a pre-#521 chain: no dataset ID, no version number.
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 2)
	v1, v2 := vs[0], vs[1]
	require.Equal(t, v1.UploadID, v2.PreviousManifestID)
	for _, m := range vs {
		m.DatasetID, m.VersionOrdinal = "", 0
		require.NoError(t, m.UploadToS3(ctx, e.s3, true))
	}

	// Reading the chain takes v1's manifest twice: the listing, then the
	// chain walk. Every read after that fails.
	p.s3Client = failReadsAfter(e, manifest.UploadKey(p.prefix, v1.UploadID, manifest.ManifestFileNameGZ), 2)
	touchFile(t, src, "b.txt", "cargoship-test b, v3\n", time.Now().Add(-30*time.Minute))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)

	m3, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, res.Result.UploadID)
	require.NoError(t, err)
	assert.Equal(t, v2.UploadID, m3.PreviousManifestID)
	assert.Equal(t, v1.UploadID, m3.DatasetID, "the new version must stay in the legacy chain's dataset (its root's upload ID)")
}
