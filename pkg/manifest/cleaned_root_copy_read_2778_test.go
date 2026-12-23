package manifest

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// servedObject is what objectsOver answers a GetObject of a key with: body,
// or, for a status, S3's error with code.
type servedObject struct {
	body   []byte
	status int
	code   string
}

// objectsOver is an *s3.Client whose GetObject of a key in bucket b is
// objects', served over HTTP, as S3 answers one, and that tries each request
// once.
func objectsOver(t *testing.T, objects map[string]servedObject) *s3.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o, ok := objects[strings.TrimPrefix(r.URL.Path, "/b/")]
		if !ok {
			o = servedObject{status: http.StatusNotFound, code: "NoSuchKey"}
		}
		if o.status != 0 {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(o.status)
			_, _ = fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message></Error>", o.code, o.code)
			return
		}
		_, _ = w.Write(o.body)
	}))
	t.Cleanup(srv.Close)
	return s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true,
		RetryMaxAttempts: 1, Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")})
}

// TestMarkOwnCleanedRoots_AReadOfTheManifestThereThatFails pins #2778
// review round 2, 3. A manifest in a version's own root under the cleaned
// prefix refuses its files unless it is a copy of the version's
// (copiedHere), which reading it tells. Any failure of that read refused
// them for good, "No flag makes cargoship read them", a 503, a timeout or a
// cancelled read alike. A manifest gone since the listing is none; one S3
// refuses the read of can't be told, as a listing it refuses can't, and is
// read as v0.54.0 read it; one that doesn't decode isn't a copy, and
// refuses; any other failure is the read's.
func TestMarkOwnCleanedRoots_AReadOfTheManifestThereThatFails(t *testing.T) {
	const files = "x/y/uploads/" + id2738 + "/files/a.txt"
	const at = "x/y/uploads/" + id2738 + "/manifest.json.gz"
	copied, err := ownCleaned2738("x//y", "a.txt", files).ToJSONCompressed()
	require.NoError(t, err)
	for _, tc := range []struct {
		name      string
		object    servedObject
		held      bool // refused, as another upload's
		unchecked bool // refused, as the read's error
	}{
		{name: "a copy", object: servedObject{body: copied}},
		{name: "a 503", object: servedObject{status: http.StatusServiceUnavailable, code: "ServiceUnavailable"}, unchecked: true},
		{name: "a 500", object: servedObject{status: http.StatusInternalServerError, code: "InternalError"}, unchecked: true},
		{name: "gone since the listing", object: servedObject{status: http.StatusNotFound, code: "NoSuchKey"}},
		{name: "denied", object: servedObject{status: http.StatusForbidden, code: "AccessDenied"}},
		{name: "one that doesn't decode", object: servedObject{body: []byte("not a manifest")}, held: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c := objectsOver(t, map[string]servedObject{at: tc.object})
			m := ownCleaned2738("x//y", "a.txt", files)
			markOwnCleanedRoots(ctx, &treeLister{keys: []string{at, files}}, func(key string) (*Manifest, error) {
				return readManifestObject(ctx, c, "b", key)
			}, "b", "x//y", m)
			k := NewObjectKeys(m, "x//y")
			err := k.CompactedRootErr(k.Key(files))
			assert.Equal(t, tc.held, IsCleanedRootHeld(err), "held: %v", err)
			assert.Equal(t, tc.unchecked, IsCleanedRootUnchecked(err), "unchecked: %v", err)
			if !tc.held && !tc.unchecked {
				assert.NoError(t, err)
				assert.Equal(t, files, k.Key(files), "read where the upload stored it")
			}
			if tc.unchecked {
				assert.Contains(t, err.Error(), "s3://b/"+at)
				assert.NotContains(t, err.Error(), "No flag makes cargoship read them")
			}
		})
	}
	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		m := ownCleaned2738("x//y", "a.txt", files)
		markOwnCleanedRoots(ctx, &treeLister{keys: []string{at, files}}, func(string) (*Manifest, error) {
			cancel()
			return nil, ctx.Err()
		}, "b", "x//y", m)
		k := NewObjectKeys(m, "x//y")
		err := k.CompactedRootErr(k.Key(files))
		assert.True(t, IsCleanedRootUnchecked(err), "the read's error: %v", err)
		assert.ErrorIs(t, err, context.Canceled)
	})
}
