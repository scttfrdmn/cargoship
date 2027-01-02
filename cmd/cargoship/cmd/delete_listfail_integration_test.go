//go:build integration

package cmd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// listDenyingEndpoint points the CLI at a proxy in front of the emulator that
// answers every ListObjectsV2 with AccessDenied, the way a role without
// s3:ListBucket (or a throttled listing) fails.
func listDenyingEndpoint(t *testing.T) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("list-type") {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`))
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
}

// TestDelete_ListFailureNeverFailsOpen pins #1026: when the uploads under the
// prefix can't be listed, whether another version depends on the target is
// unknown. --force used to skip that check, so a throttled or denied listing
// made the guard fail open; now nothing overrides it.
func TestDelete_ListFailureNeverFailsOpen(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "20260101-target", Bucket: e.bucket, Prefix: "ds",
		Files: []manifest.FileEntry{{Path: "/src/a", Size: 1, S3Key: "ds/uploads/20260101-target/files/a", ObjectETag: "e", Mode: new(uint32(0o644))}}}
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))
	_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String("ds/uploads/20260101-target/files/a"),
		Body: http.NoBody})
	require.NoError(t, err)
	listDenyingEndpoint(t)

	for _, flags := range [][]string{{"--yes"}, {"--yes", "--allow-dependents", "--allow-unreadable"}} { // #3171: --force, --yes's alias, is gone
		c := NewDeleteCmd()
		c.SetArgs(append([]string{"--bucket", e.bucket, "--prefix", "ds", "--upload-id", m.UploadID, "--region", testRegion}, flags...))
		c.SilenceUsage, c.SilenceErrors = true, true
		err := c.Execute()
		require.Error(t, err, "delete %v went ahead without knowing whether anything depends on the upload", flags)
		assert.Contains(t, err.Error(), "unable to verify", "flags %v", flags)
		assert.Len(t, e.keys(t, "ds"), 2, "delete %v removed objects although the listing failed", flags)
	}
}
