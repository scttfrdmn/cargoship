package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// unfinishedLister answers ListObjectsV2 from keys, a bucket's, in pages of the
// request's MaxKeys, and records each listing's bucket and prefix. pages, when
// set, answers the listings in turn instead. A bucket in fail fails.
type unfinishedLister struct {
	keys   map[string][]string // bucket → keys, sorted
	pages  []*s3.ListObjectsV2Output
	fail   map[string]bool
	listed []string // "bucket/prefix", once per listing
}

func (f *unfinishedLister) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	bucket, prefix := aws.ToString(in.Bucket), aws.ToString(in.Prefix)
	f.listed = append(f.listed, bucket+"/"+prefix)
	if f.fail[bucket] {
		return nil, errors.New("cargoship-test 1924: NoSuchBucket")
	}
	if f.pages != nil {
		if len(f.pages) == 0 {
			return nil, errors.New("cargoship-test 1924: listed past the last page")
		}
		out := f.pages[0]
		f.pages = f.pages[1:]
		return out, nil
	}
	out := &s3.ListObjectsV2Output{}
	for _, k := range f.keys[bucket] {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		if len(out.Contents) == int(aws.ToInt32(in.MaxKeys)) {
			out.IsTruncated, out.NextContinuationToken = aws.Bool(true), aws.String("next")
			break
		}
		out.Contents = append(out.Contents, types.Object{Key: aws.String(k)})
	}
	return out, nil
}

// uploads returns the upload ids f listed under prefix, once each, in turn.
func (f *unfinishedLister) uploads(prefix string) []string {
	var ids []string
	for _, l := range f.listed {
		_, rest, ok := strings.Cut(l, "/"+manifest.UploadsPrefix(prefix))
		if id, _, _ := strings.Cut(rest, "/"); ok && (len(ids) == 0 || ids[len(ids)-1] != id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// TestUnfinishedUploads_OneFilePerWriter pins #1924 review round 2's F1:
// every agent on a host kept its list in one file, and saved its own copy
// without reading the others', so the last to save dropped every other
// writer's uploads. Each writer has a file of its own.
func TestUnfinishedUploads_OneFilePerWriter(t *testing.T) {
	wA, wB := fmt.Sprintf("list-a-%x", time.Now().UnixNano()), fmt.Sprintf("list-b-%x", time.Now().UnixNano())
	a, _, err := loadUnfinishedUploads(wA)
	require.NoError(t, err)
	b, _, err := loadUnfinishedUploads(wB)
	require.NoError(t, err)
	require.NotEqual(t, a.path, b.path)
	require.NoError(t, a.add(unfinishedUpload{UploadID: "a1", Bucket: "b", Prefix: "p", WriterID: wA, RetiredAt: time.Now()}))
	require.NoError(t, b.add(unfinishedUpload{UploadID: "b1", Bucket: "b", Prefix: "p", WriterID: wB, RetiredAt: time.Now()}))
	for _, c := range []struct{ writer, want string }{{wA, "a1"}, {wB, "b1"}} {
		again, _, err := loadUnfinishedUploads(c.writer)
		require.NoError(t, err)
		ids, _ := again.forWriter(c.writer)
		assert.Equal(t, []string{c.want}, ids, "%s's uploads, after the other writer saved", c.writer)
	}
	_, _, err = loadUnfinishedUploads("../elsewhere")
	assert.Error(t, err, "a writer id that isn't a path segment")
}

// TestFirstKeys pins #1924 review round 2's F4: an empty page that is
// truncated isn't the end of a listing. A versioned or Object Lock bucket
// whose prefix holds delete markers can return one, and leftUnder took it for
// an upload nothing is left under, and dropped the upload. It follows the
// token, up to maxEmptyListPages pages, and then fails, so the upload is kept.
func TestFirstKeys(t *testing.T) {
	empty := func(truncated bool) *s3.ListObjectsV2Output {
		out := &s3.ListObjectsV2Output{IsTruncated: aws.Bool(truncated)}
		if truncated {
			out.NextContinuationToken = aws.String("cargoship-test-1924")
		}
		return out
	}
	page := func(keys ...string) *s3.ListObjectsV2Output {
		out := &s3.ListObjectsV2Output{IsTruncated: aws.Bool(false)}
		for _, k := range keys {
			out.Contents = append(out.Contents, types.Object{Key: aws.String(k)})
		}
		return out
	}
	many := func(n int) []*s3.ListObjectsV2Output {
		var pages []*s3.ListObjectsV2Output
		for range n {
			pages = append(pages, empty(true))
		}
		return pages
	}
	for _, c := range []struct {
		name    string
		pages   []*s3.ListObjectsV2Output
		want    []string
		wantErr string
		lists   int
	}{
		{name: "a key on the first page", pages: []*s3.ListObjectsV2Output{page("u/chunk-0000")}, want: []string{"u/chunk-0000"}, lists: 1},
		{name: "an empty last page", pages: []*s3.ListObjectsV2Output{empty(false)}, lists: 1},
		{name: "an empty truncated page, then a key", pages: []*s3.ListObjectsV2Output{empty(true), page("u/chunk-0000")},
			want: []string{"u/chunk-0000"}, lists: 2},
		{name: "empty truncated pages, then an empty last one", pages: append(many(3), empty(false)), lists: 4},
		{name: "a truncated page with no token", pages: []*s3.ListObjectsV2Output{{IsTruncated: aws.Bool(true)}}, lists: 1},
		{name: "too many empty pages", pages: many(maxEmptyListPages + 1), wantErr: "empty pages, each truncated",
			lists: maxEmptyListPages},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &unfinishedLister{pages: c.pages}
			got, err := firstKeys(context.Background(), f, "b", "u/", 1)
			if c.wantErr != "" {
				require.ErrorContains(t, err, c.wantErr)
			} else {
				require.NoError(t, err)
				assert.Equal(t, c.want, got)
			}
			assert.Len(t, f.listed, c.lists, "listings")
		})
	}
}

// TestUnfinishedUploads_Recheck_r2 pins #1924 review round 2's F3, F1 and
// N5. The agent rechecked an upload only with the client of a watch path
// in its bucket, so one whose watch path was moved or removed was never
// dropped. It lists each with the agent's client, whatever its bucket, and
// keeps one only on a listing error, or with objects left and no final
// manifest. It checks only its writer's entries. It checks at most
// unfinishedRecheckBudget a time, so a long list doesn't stall a cycle, and
// the next check takes the next ones.
func TestUnfinishedUploads_Recheck_r2(t *testing.T) {
	const prefix = "base/writers/w1"
	under := func(id string) string { return manifest.UploadsPrefix(prefix) + id + "/" }
	retired := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	entry := func(id, bucket, writer string) unfinishedUpload {
		return unfinishedUpload{UploadID: id, Bucket: bucket, Prefix: prefix, WriterID: writer, RetiredAt: retired}
	}

	t.Run("any bucket, with the agent's client", func(t *testing.T) {
		f := &unfinishedLister{keys: map[string][]string{"moved": {under("left") + "chunk-0000"}}, fail: map[string]bool{"gone": true}}
		u := &unfinishedUploads{writer: "w1", Uploads: []unfinishedUpload{entry("deleted", "moved", "w1"),
			entry("left", "moved", "w1"), entry("unlisted", "gone", "w1")}}
		dropped, errs := u.recheck(context.Background(), f)
		assert.Equal(t, 1, dropped, "the deleted one, in a bucket no watch path names")
		require.Len(t, errs, 1)
		assert.ErrorContains(t, errs[0], "list s3://gone/"+under("unlisted"))
		assert.Equal(t, []unfinishedUpload{entry("left", "moved", "w1"), entry("unlisted", "gone", "w1")}, u.Uploads)
	})

	t.Run("only its writer's", func(t *testing.T) {
		f := &unfinishedLister{}
		u := &unfinishedUploads{writer: "w1", Uploads: []unfinishedUpload{entry("mine", "b", "w1"), entry("theirs", "b", "w2")}}
		dropped, errs := u.recheck(context.Background(), f)
		assert.Empty(t, errs)
		assert.Equal(t, 1, dropped)
		assert.Equal(t, []unfinishedUpload{entry("theirs", "b", "w2")}, u.Uploads, "another writer's isn't checked")
		assert.Equal(t, []string{"mine"}, f.uploads(prefix))
	})

	t.Run("no client", func(t *testing.T) {
		u := &unfinishedUploads{writer: "w1", Uploads: []unfinishedUpload{entry("kept", "b", "w1")}}
		dropped, errs := u.recheck(context.Background(), nil)
		assert.Zero(t, dropped)
		assert.Empty(t, errs)
		assert.Len(t, u.Uploads, 1)
	})

	t.Run("a budget, in turn", func(t *testing.T) {
		const n = unfinishedRecheckBudget + 5
		f := &unfinishedLister{keys: map[string][]string{}}
		u := &unfinishedUploads{writer: "w1"}
		var all []string
		for i := range n {
			id := fmt.Sprintf("u%02d", i)
			all = append(all, id)
			f.keys["b"] = append(f.keys["b"], under(id)+"chunk-0000")
			u.Uploads = append(u.Uploads, entry(id, "b", "w1"))
		}
		dropped, errs := u.recheck(context.Background(), f)
		require.Empty(t, errs)
		assert.Zero(t, dropped, "each has a chunk left")
		first := f.uploads(prefix)
		assert.Equal(t, all[:unfinishedRecheckBudget], first, "the first check takes the budget's worth")
		require.Len(t, u.Uploads, n)
		assert.Equal(t, all[unfinishedRecheckBudget], u.Uploads[0].UploadID, "the ones checked go to the end")

		f.listed = nil
		_, errs = u.recheck(context.Background(), f)
		require.Empty(t, errs)
		second := f.uploads(prefix)
		require.Len(t, second, unfinishedRecheckBudget)
		assert.Equal(t, all[unfinishedRecheckBudget:], second[:5], "the next check takes the ones not checked first")
	})
}
