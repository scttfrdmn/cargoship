package pipeline

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// xmlS3 returns an S3 client of an S3 that answers each request with answer.
func xmlS3(t *testing.T, answer http.HandlerFunc) *s3.Client {
	t.Helper()
	srv := httptest.NewServer(answer)
	t.Cleanup(srv.Close)
	return s3.NewFromConfig(aws.Config{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""), RetryMaxAttempts: 1},
		func(o *s3.Options) { o.UsePathStyle = true })
}

// TestListStoredSizes_DecodesWhatS3Encoded drives the skip check's listing
// (#2270) through the SDK, against an S3 that answers in XML. A key can hold
// a character XML 1.0 can't carry, U+0001 in a file's name for one, and the
// SDK's decoder refuses a page that holds one, so the keys are asked for
// URL-encoded. They are decoded only where the answer says they are: a store
// that ignores the request lists them as they are, and a "+" or a "%" in one
// is the key's own.
func TestListStoredSizes_DecodesWhatS3Encoded(t *testing.T) {
	for _, tc := range []struct {
		name, encoding, listed, want string
	}{
		{"S3 encodes", "url", "pfx/uploads/u/files/a+b%2Bc%25d%01%C3%A9", "pfx/uploads/u/files/a b+c%d\x01é"},
		{"a store that ignores the request", "", "pfx/uploads/u/files/a+b%2Bc", "pfx/uploads/u/files/a+b%2Bc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu    sync.Mutex
				asked []string
			)
			client := xmlS3(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				asked = append(asked, r.URL.Query().Get("encoding-type"))
				mu.Unlock()
				var enc string
				if tc.encoding != "" {
					enc = "<EncodingType>" + tc.encoding + "</EncodingType>"
				}
				w.Header().Set("Content-Type", "application/xml")
				_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>bkt</Name>`+
					`<Prefix>pfx/uploads/u/</Prefix>%s<KeyCount>1</KeyCount><IsTruncated>false</IsTruncated>`+
					`<Contents><Key>%s</Key><Size>5</Size></Contents></ListBucketResult>`, enc, tc.listed)
			})
			sizes, err := listStoredSizes(context.Background(), client, "bkt", "pfx/uploads/u/")
			require.NoError(t, err)
			assert.Equal(t, map[string]int64{tc.want: 5}, sizes)
			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, []string{"url"}, asked, "the keys are asked for URL-encoded")
		})
	}

	// #2270 review: a key that can't be decoded failed the whole listing, so
	// the check of every object under the root fell back to a HEAD, which a
	// --write-only writer's role is refused. It is left out, as an object
	// the listing doesn't match: the object it names, if any, is stored again.
	t.Run("a key that isn't URL-encoded where S3 says it is", func(t *testing.T) {
		client := xmlS3(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>bkt</Name>`+
				`<EncodingType>url</EncodingType><IsTruncated>false</IsTruncated>`+
				`<Contents><Key>pfx/uploads/u/files/a%zz</Key><Size>5</Size></Contents>`+
				`<Contents><Key>pfx/uploads/u/files/b+c</Key><Size>6</Size></Contents></ListBucketResult>`)
		})
		sizes, err := listStoredSizes(context.Background(), client, "bkt", "pfx/uploads/u/")
		require.NoError(t, err, "one key that can't be decoded must not fail the listing of the rest")
		assert.Equal(t, map[string]int64{"pfx/uploads/u/files/b c": 6}, sizes,
			"the key that can't be decoded matches nothing, and the others are listed")
	})
}
