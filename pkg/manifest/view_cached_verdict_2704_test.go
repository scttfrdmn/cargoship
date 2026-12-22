package manifest

import (
	"context"
	"encoding/xml"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// listedOver is an *s3.Client whose ListObjectsV2 is l's, served over HTTP,
// so a verdict cachedPrefixHoldsUpload reaches with it is kept for the
// process, as one a real client's is.
func listedOver(t *testing.T, l *treeLister) *s3.Client {
	t.Helper()
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		in := &s3.ListObjectsV2Input{Prefix: aws.String(q.Get("prefix")), Delimiter: aws.String(q.Get("delimiter"))}
		if v := q.Get("start-after"); v != "" {
			in.StartAfter = aws.String(v)
		}
		if v := q.Get("continuation-token"); v != "" {
			in.ContinuationToken = aws.String(v)
		}
		if n, err := strconv.Atoi(q.Get("max-keys")); err == nil {
			in.MaxKeys = aws.Int32(int32(n)) // #nosec G109 G115 -- a test's page size
		}
		mu.Lock()
		out, err := l.ListObjectsV2(r.Context(), in)
		mu.Unlock()
		if err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		type object struct {
			Key  string `xml:"Key"`
			Size int64  `xml:"Size"`
		}
		type common struct {
			Prefix string `xml:"Prefix"`
		}
		res := struct {
			XMLName        xml.Name `xml:"ListBucketResult"`
			Prefix         string   `xml:"Prefix"`
			KeyCount       int      `xml:"KeyCount"`
			IsTruncated    bool     `xml:"IsTruncated"`
			NextToken      string   `xml:"NextContinuationToken,omitempty"`
			Contents       []object `xml:"Contents"`
			CommonPrefixes []common `xml:"CommonPrefixes"`
		}{Prefix: aws.ToString(in.Prefix), KeyCount: len(out.Contents), IsTruncated: aws.ToBool(out.IsTruncated),
			NextToken: aws.ToString(out.NextContinuationToken)}
		for _, o := range out.Contents {
			res.Contents = append(res.Contents, object{Key: aws.ToString(o.Key), Size: 1})
		}
		for _, p := range out.CommonPrefixes {
			res.CommonPrefixes = append(res.CommonPrefixes, common{Prefix: aws.ToString(p.Prefix)})
		}
		w.Header().Set("Content-Type", "application/xml")
		_ = xml.NewEncoder(w).Encode(res)
	}))
	t.Cleanup(srv.Close)
	return s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")})
}

// TestMarkCachedView_ListsAfreshThroughTheProcesssVerdict pins the #2704
// review, round 2, 1, through the verdict a real client's process keeps
// (cachedPrefixHoldsUpload). A ghostship agent runs cycle after cycle in one
// process, and each reads its manifest cache's view back and judges its
// compacted version's files of the root a prune merged into it again
// (MarkCachedView). It took the process's verdict that no dataset is stored
// at x/y, reached by the first cycle's listing, so once one was stored
// there, every later cycle read the file under x/y, where that dataset's
// upload v1 may store another. It lists afresh now, and its verdict is the
// process's: a read from S3 after it agrees, without listing again.
func TestMarkCachedView_ListsAfreshThroughTheProcesssVerdict(t *testing.T) {
	const cleaned, typed = "x/y/uploads/v1/files/data.bin", "x//y/x/y/uploads/v1/files/data.bin"
	ctx := context.Background()
	lister := &treeLister{}
	c := listedOver(t, lister)
	view := viewOverCompacted2689(t, lister)

	first := readBackView(t, view) // the agent's first cycle
	MarkCachedView(ctx, c, "b", "x//y", first)
	k := NewObjectKeys(first, "x//y")
	require.Equal(t, cleaned, k.Key(cleaned), "no dataset is stored at x/y: read where v1 stored it")
	require.NoError(t, k.CompactedRootErr(k.Key(cleaned)))

	lister.keys = append(lister.keys, "x/y/uploads/v7/manifest.json.gz") // a dataset stored at x/y since
	next := readBackView(t, view)                                        // a later cycle, in the same process
	MarkCachedView(ctx, c, "b", "x//y", next)
	k = NewObjectKeys(next, "x//y")
	assert.Equal(t, typed, k.Key(cleaned), "read under the prefix as typed")
	err := k.CompactedRootErr(k.Key(cleaned))
	require.Error(t, err, "and refused, naming the dataset")
	assert.True(t, errors.As(err, new(*compactedRootHeldError)), "%v", err)

	requests := lister.requests
	fromS3 := compacted2689()
	markCompactedAncestors(ctx, c, "b", "x//y", fromS3)
	assert.Equal(t, requests, lister.requests, "a read from S3 takes the verdict the cycle reached")
	k = NewObjectKeys(fromS3, "x//y")
	assert.True(t, errors.As(k.CompactedRootErr(k.Key(cleaned)), new(*compactedRootHeldError)), "and agrees with it")
}
