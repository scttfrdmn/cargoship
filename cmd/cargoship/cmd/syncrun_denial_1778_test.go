package cmd

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestIsAccessDenied_AForbiddenThatIsNoPermissionIsNoDenial pins #1778 nit 3:
// S3 answers a bad signature, a skewed clock and an unknown access key with a
// 403 too, and none of them is a permission S3 refuses, so none is a denial.
// isDenial judges an S3 error by its API error code only; its comment said it
// matched any HTTP 403. #1777's s3:ListBucket remedy relies on the code: a
// version listing refused with SignatureDoesNotMatch must not say to grant a
// permission. The errors come from the SDK's own client, so the chain is the
// one S3 gives: an *s3shared.ResponseError, whose Unwrap goes straight to the
// API error, past the *awshttp.ResponseError it embeds. A HEAD's 403 has no
// body, and S3's client codes it Forbidden, a denial.
func TestIsAccessDenied_AForbiddenThatIsNoPermissionIsNoDenial(t *testing.T) {
	for _, tc := range []struct {
		code   string // "": a HEAD, whose 403 has no body
		denial bool
	}{
		{"AccessDenied", true},
		{"", true},
		{"SignatureDoesNotMatch", false},
		{"RequestTimeTooSkewed", false},
		{"InvalidAccessKeyId", false},
	} {
		name := tc.code
		if name == "" {
			name = "a HEAD with no body"
		}
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusForbidden)
				if tc.code != "" {
					_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code>`+
						`<Message>cargoship-test 1778</Message></Error>`, tc.code)
				}
			}))
			t.Cleanup(srv.Close)
			client := s3.NewFromConfig(aws.Config{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL),
				Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")},
				func(o *s3.Options) { o.UsePathStyle = true; o.RetryMaxAttempts = 1 })

			var err error
			if tc.code == "" {
				_, err = client.HeadObject(context.Background(), &s3.HeadObjectInput{
					Bucket: aws.String("b"), Key: aws.String("p/uploads/u/manifest.json.gz")})
			} else {
				_, err = client.ListObjectsV2(context.Background(), &s3.ListObjectsV2Input{
					Bucket: aws.String("b"), Prefix: aws.String("p/uploads/")})
			}
			require.Error(t, err)
			require.ErrorContains(t, err, "StatusCode: 403")
			t.Log(err)
			assert.Equal(t, tc.denial, isAccessDenied(err), "%v", err)
		})
	}
}
