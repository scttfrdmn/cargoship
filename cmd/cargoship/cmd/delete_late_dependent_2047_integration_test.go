//go:build integration

package cmd

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDelete_ADependentWrittenDuringItsLastListingsIsRefused pins #2047
// (#1621 item 8). delete re-checked for dependents after its prompt, then
// re-listed the upload's multipart uploads and its objects at an earlier
// release's keys before its first delete batch. A version chained onto the
// upload in that window wasn't seen: the delete went ahead, and the new
// version's chain was broken. The dependents re-check now runs after the
// upload's own re-checks, just before the stale multipart uploads are
// aborted and the objects deleted.
//
// v2 builds on v1, whose first chunk a balance before #1637 stored at its
// prior key, so delete checks whether another upload stores it there. v2's
// manifest is set aside before the delete, so v1 has no dependent when
// delete first looks, and it is put back at one of the re-check's requests:
// its first listing of v1's multipart uploads (delete lists them once per
// upload root before its prompt, and again after it), or its first look at
// the prior key after that.
func TestDelete_ADependentWrittenDuringItsLastListingsIsRefused(t *testing.T) {
	isUploadsListing := func(r *http.Request) bool {
		return r.Method == http.MethodGet && r.URL.Query().Has("uploads")
	}
	// StoredUploads' look for a manifest object in a root, which since #2169
	// lists the root's manifest.… names with a "/" delimiter, not one key.
	isPriorKeyLook := func(r *http.Request) bool {
		q := r.URL.Query()
		return r.Method == http.MethodGet && q.Get("list-type") == "2" && q.Get("delimiter") == "/" &&
			strings.HasSuffix(q.Get("prefix"), "/manifest.")
	}
	for _, c := range []struct {
		name string
		// at picks the request, given how many listings of v1's multipart
		// uploads delete made up to it, counting it, and how many it makes
		// before its prompt.
		at func(r *http.Request, listings, before int32) bool
	}{
		{"at the multipart uploads' re-listing", func(r *http.Request, listings, before int32) bool {
			return isUploadsListing(r) && listings == before+1
		}},
		{"at the prior key's re-check", func(r *http.Request, listings, before int32) bool {
			return isPriorKeyLook(r) && listings > before
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			const line = "cargoship-test 2047 late dependent ..............................\n"
			src := writeSourceTree(t, map[string]string{"a.bin": bigFile(line, 6)})
			require.NoError(t, e.sync(t, src, prior1637))
			vs := deletionTestVersions(t, e, prior1637)
			require.Len(t, vs, 1)
			require.NotEmpty(t, vs[0].Chunks, "v1 must be chunked")
			e.rebalanced1637(t, vs[0])
			touchFile(t, src, "b.txt", "keep b\n", time.Now().Add(-time.Hour))
			require.NoError(t, e.sync(t, src, prior1637))
			vs = deletionTestVersions(t, e, prior1637)
			require.Len(t, vs, 2)
			v1, v2 := vs[0].UploadID, vs[1].UploadID
			require.Equal(t, v1, vs[1].PreviousManifestID, "v2 builds on v1")

			ctx := context.Background()
			saved := map[string][]byte{}
			for _, k := range e.keysUnder(t, prior1637, v2) {
				if !strings.Contains(k[strings.LastIndex(k, "/")+1:], "manifest") {
					continue
				}
				out, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
				require.NoError(t, err)
				body, err := io.ReadAll(out.Body)
				_ = out.Body.Close()
				require.NoError(t, err)
				saved[k] = body
				_, err = e.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
				require.NoError(t, err)
			}
			require.NotEmpty(t, saved, "v2's manifest set aside")
			require.Len(t, deletionTestVersions(t, e, prior1637), 1, "v1 has no dependent when delete first looks")

			before := int32(len(uploadRoots(prior1637, v1)))
			var listings atomic.Int32
			at := func(r *http.Request) bool {
				n := listings.Load()
				if isUploadsListing(r) {
					n = listings.Add(1)
				}
				return c.at(r, n, before)
			}
			var putBack atomic.Bool
			compactionHook(t, at, true, func(*http.Request) {
				for k, body := range saved {
					_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k), Body: bytes.NewReader(body)})
					assert.NoError(t, err)
				}
				putBack.Store(true)
			})

			// #2663 review round 4, finding 5: the prior key is outside every
			// root of the prefix, so deleting the object there takes consent.
			out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prior1637+"/uploads/"+v1, "--yes",
				"--allow-outside-objects", "--region", testRegion)
			require.True(t, putBack.Load(), "v2's manifest was put back during the delete:\n%s", out)
			require.Error(t, err, "v2, written during the delete, builds on v1:\n%s", out)
			assert.Contains(t, err.Error(), "found re-checking just before the delete")
			assert.Contains(t, err.Error(), v2)
			assert.NotContains(t, out, "Deletion complete")
			assert.Len(t, deletionTestVersions(t, e, prior1637), 2, "nothing was deleted: v1 is still there for v2")
		})
	}
}
