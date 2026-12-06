//go:build integration

package cmd

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// noDelimitedListing is c with every "/"-delimited listing denied, as a
// hand-written policy that lists uploads/<id>/ but not uploads/ itself
// denies the listing that names the uploads still stored.
func noDelimitedListing(c *s3.Client) *s3.Client {
	deny := middleware.InitializeMiddlewareFunc("noDelimitedListing", func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if l, ok := in.Parameters.(*s3.ListObjectsV2Input); ok && aws.ToString(l.Delimiter) == "/" {
			return middleware.InitializeOutput{}, middleware.Metadata{}, &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
		}
		return next.HandleInitialize(ctx, in)
	})
	return s3.New(c.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(deny, middleware.After)
		})
	})
}

// TestRunOneSync_DeniedUploadsListingWarns pins #1643's review: a role S3
// denies the listing of uploads/ to failed every cycle once the writer
// looked for deleted versions under the one it builds on, while a denied
// listing of that version itself only warns. The cycle builds on the version,
// as before #1643, and the heartbeat says what it couldn't check.
func TestRunOneSync_DeniedUploadsListingWarns(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	p := fleetCycleParams(t, e, src, noDelimitedListing(fleetRoleS3(e.s3, "writers/w1", nil)))
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	touchFile(t, src, "a.txt", "cargoship-test a, v2\n", time.Now().Add(-time.Hour))

	res, err := runOneSync(ctx, p)
	require.NoError(t, err, "a denied listing of uploads/ must not fail the cycle")
	assert.Equal(t, deltaSourceCache, res.DeltaSource)
	assert.Contains(t, res.ParentWarning, "denied")
	assert.Contains(t, res.ParentWarning, "iam-policy --write-only")
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 2)
	assert.Equal(t, first.Result.UploadID, vs[1].PreviousManifestID, "it builds on the version, never reading the denial as a delete")
}
