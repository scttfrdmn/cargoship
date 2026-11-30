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
)

// TestUpload_LeadingSlashPrefixUsesTheNormalizedLayout pins #1118 for upload:
// "s3://b//p" and "s3://b//" must store every object under the same keys as
// "s3://b/p" and "s3://b", never under "/p/uploads/…" or "//uploads/…".
func TestUpload_LeadingSlashPrefixUsesTheNormalizedLayout(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n"})
	for _, tc := range []struct{ typed, want string }{
		{"/lead", "lead/uploads/"},
		{"//lead2//", "lead2/uploads/"},
		{"/", "uploads/"},
	} {
		_, err := e.upload(t, src, tc.typed)
		require.NoError(t, err, tc.typed)
	}
	// create upload takes the prefix as a flag, and fed it to the pipeline as typed.
	for _, typed := range []string{"/lead3", "lead4/"} {
		c := NewCreatePipelineCmd()
		c.SetArgs([]string{src, "--bucket", e.bucket, "--prefix", typed, "--region", testRegion, "--quiet"})
		c.SilenceUsage = true
		var err error
		_ = captureStdout(t, func() { err = c.Execute() })
		require.NoError(t, err, typed)
	}
	var all []string
	p := s3.NewListObjectsV2Paginator(e.s3, &s3.ListObjectsV2Input{Bucket: aws.String(e.bucket)})
	for p.HasMorePages() {
		page, err := p.NextPage(context.Background())
		require.NoError(t, err)
		for _, o := range page.Contents {
			all = append(all, aws.ToString(o.Key))
		}
	}
	require.NotEmpty(t, all)
	for _, k := range all {
		assert.False(t, strings.HasPrefix(k, "/"), "key %q has a leading slash", k)
		assert.NotContains(t, k, "//", "key %q has an empty segment", k)
	}
}
