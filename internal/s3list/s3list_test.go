package s3list_test

import (
	"context"
	"net/url"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/internal/s3list/s3listtest"
)

// listKeys lists every key under prefix with pages, and the common prefixes.
func listKeys(t *testing.T, pages *s3.ListObjectsV2Paginator) (keys, prefixes []string, err error) {
	t.Helper()
	for pages.HasMorePages() {
		page, err := pages.NextPage(context.Background())
		if err != nil {
			return keys, prefixes, err
		}
		for _, o := range page.Contents {
			keys = append(keys, aws.ToString(o.Key))
		}
		for _, p := range page.CommonPrefixes {
			prefixes = append(prefixes, aws.ToString(p.Prefix))
		}
	}
	return keys, prefixes, nil
}

// TestS3XML pins what #2610 is about, through the SDK's own XML decoder: S3
// lists keys in XML 1.0 unless a listing asks for them URL-encoded, and XML
// 1.0 can't carry a control character, nor a CR as it is.
func TestS3XML(t *testing.T) {
	t.Run("a control character fails the page", func(t *testing.T) {
		srv := s3listtest.NewServer(t, s3listtest.Keys("p/a", "p/a\x01b", "p/c"), nil)
		_, _, err := listKeys(t, s3.NewListObjectsV2Paginator(srv.Client(),
			&s3.ListObjectsV2Input{Bucket: aws.String("bucket"), Prefix: aws.String("p/")}))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "illegal character code U+0001")
	})
	t.Run("a CR is read as an LF", func(t *testing.T) {
		srv := s3listtest.NewServer(t, s3listtest.Keys("p/Icon\r"), nil)
		keys, _, err := listKeys(t, s3.NewListObjectsV2Paginator(srv.Client(),
			&s3.ListObjectsV2Input{Bucket: aws.String("bucket"), Prefix: aws.String("p/")}))
		require.NoError(t, err)
		assert.Equal(t, []string{"p/Icon\n"}, keys)
	})
}

// awkward are keys a listing in XML can't give back, or that URL-encoding
// would give back wrong if it were decoded wrong.
var awkward = []string{"p/Icon\r", "p/a\x01b", "p/a b+c%d", "p/café", "p/tab\tlf\n", "p/x//y", "p/&<>\"'"}

// TestNewListObjectsV2Paginator lists every key as S3 holds it, over pages,
// and asks for each page URL-encoded.
func TestNewListObjectsV2Paginator(t *testing.T) {
	srv := s3listtest.NewServer(t, s3listtest.Keys(append([]string{"o/other"}, awkward...)...), nil)
	keys, _, err := listKeys(t, s3list.NewListObjectsV2Paginator(srv.Client(),
		&s3.ListObjectsV2Input{Bucket: aws.String("bucket"), Prefix: aws.String("p/"), MaxKeys: aws.Int32(2)}))
	require.NoError(t, err)
	assert.ElementsMatch(t, awkward, keys)
	reqs := srv.Requests()
	require.Len(t, reqs, 4, "seven keys, two a page")
	for i, q := range reqs {
		assert.Equal(t, "url", q.Get("encoding-type"), "page %d", i)
	}
}

// TestListObjectsV2_EchoedFields decodes each field of the answer S3
// encodes: the prefix, delimiter and start-after it echoes, and the common
// prefixes, as well as each key.
func TestListObjectsV2_EchoedFields(t *testing.T) {
	srv := s3listtest.NewServer(t, s3listtest.Keys("p\r/\x01d/x", "p\r/\x01d/y", "p\r/a\x01", "p\r/b+"), nil)
	out, err := s3list.ListObjectsV2(context.Background(), srv.Client(), &s3.ListObjectsV2Input{
		Bucket: aws.String("bucket"), Prefix: aws.String("p\r/"), Delimiter: aws.String("/"),
		StartAfter: aws.String("p\r/\x01"),
	})
	require.NoError(t, err)
	assert.Equal(t, "p\r/", aws.ToString(out.Prefix))
	assert.Equal(t, "/", aws.ToString(out.Delimiter))
	assert.Equal(t, "p\r/\x01", aws.ToString(out.StartAfter))
	require.Len(t, out.CommonPrefixes, 1)
	assert.Equal(t, "p\r/\x01d/", aws.ToString(out.CommonPrefixes[0].Prefix))
	require.Len(t, out.Contents, 2)
	assert.Equal(t, "p\r/a\x01", aws.ToString(out.Contents[0].Key))
	assert.Equal(t, "p\r/b+", aws.ToString(out.Contents[1].Key))
	assert.Empty(t, out.EncodingType, "the answer says its keys aren't encoded, so nothing decodes them again")
	assert.Equal(t, int64(1), aws.ToInt64(out.Contents[0].Size))
}

// TestNewListMultipartUploadsPaginator lists every upload's key as S3 holds
// it, over pages: each page's NextKeyMarker is decoded before the paginator
// sends it, as S3 takes it, so no upload is listed twice or passed over.
func TestNewListMultipartUploadsPaginator(t *testing.T) {
	uploads := []s3listtest.Upload{
		{Key: "p/Icon\r", UploadID: "u1"}, {Key: "p/Icon\r", UploadID: "u2"}, {Key: "p/a\x01b", UploadID: "u3"},
		{Key: "p/a+b", UploadID: "u4"}, {Key: "p/a b", UploadID: "u5"}, {Key: "q/x", UploadID: "u6"},
	}
	srv := s3listtest.NewServer(t, nil, uploads)
	pages := s3list.NewListMultipartUploadsPaginator(srv.Client(), &s3.ListMultipartUploadsInput{
		Bucket: aws.String("bucket"), Prefix: aws.String("p/"), MaxUploads: aws.Int32(1)})
	var got []string
	for pages.HasMorePages() {
		page, err := pages.NextPage(context.Background())
		require.NoError(t, err)
		for _, u := range page.Uploads {
			got = append(got, aws.ToString(u.Key)+" "+aws.ToString(u.UploadId))
		}
	}
	assert.Equal(t, []string{"p/Icon\r u1", "p/Icon\r u2", "p/a\x01b u3", "p/a b u5", "p/a+b u4"}, got)
	var markers []string
	for _, q := range srv.Requests() {
		assert.Equal(t, "url", q.Get("encoding-type"))
		markers = append(markers, q.Get("key-marker"))
	}
	assert.Equal(t, []string{"", "p/Icon\r", "p/Icon\r", "p/a\x01b", "p/a b"}, markers,
		"each next page is asked for from the last key as S3 holds it")

	t.Run("a control character fails a plain listing", func(t *testing.T) {
		_, err := srv.Client().ListMultipartUploads(context.Background(), &s3.ListMultipartUploadsInput{
			Bucket: aws.String("bucket"), Prefix: aws.String("p/a\x01")})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "illegal character code U+0001")
	})
}

// fakeLister answers each listing with out, whatever it asks, and records
// what it was asked; it returns the same answer each time, as a client that
// caches its pages does.
type fakeLister struct {
	objects  *s3.ListObjectsV2Output
	versions *s3.ListObjectVersionsOutput
	asked    []types.EncodingType
	markers  []string
}

func (f *fakeLister) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (
	*s3.ListObjectsV2Output, error) {
	f.asked = append(f.asked, in.EncodingType)
	return f.objects, nil
}

func (f *fakeLister) ListObjectVersions(_ context.Context, in *s3.ListObjectVersionsInput, _ ...func(*s3.Options)) (
	*s3.ListObjectVersionsOutput, error) {
	f.asked = append(f.asked, in.EncodingType)
	f.markers = append(f.markers, aws.ToString(in.KeyMarker))
	if aws.ToString(in.KeyMarker) != "" {
		return &s3.ListObjectVersionsOutput{}, nil
	}
	return f.versions, nil
}

// TestObjects_DecodesOnlyWhatS3Encoded: a store that ignores the encoding a
// listing asks for lists its keys as they are, and a "+" or "%" in one is
// the key's own; a key S3 says it encoded that doesn't decode is the key as
// stored; and neither the request nor an answer a client keeps is changed,
// so a second listing of a cached page decodes it once.
func TestObjects_DecodesOnlyWhatS3Encoded(t *testing.T) {
	ctx := context.Background()
	t.Run("a store that ignores the encoding", func(t *testing.T) {
		f := &fakeLister{objects: &s3.ListObjectsV2Output{Contents: []types.Object{{Key: aws.String("p/a+b%2Bc")}}}}
		out, err := s3list.ListObjectsV2(ctx, f, &s3.ListObjectsV2Input{})
		require.NoError(t, err)
		assert.Equal(t, "p/a+b%2Bc", aws.ToString(out.Contents[0].Key))
		assert.Equal(t, []types.EncodingType{types.EncodingTypeUrl}, f.asked)
	})
	t.Run("a key that doesn't decode", func(t *testing.T) {
		f := &fakeLister{objects: &s3.ListObjectsV2Output{EncodingType: types.EncodingTypeUrl,
			Contents: []types.Object{{Key: aws.String("p/50%off")}, {Key: aws.String("p/a+b")}}}}
		out, err := s3list.ListObjectsV2(ctx, f, nil)
		require.NoError(t, err)
		assert.Equal(t, "p/50%off", aws.ToString(out.Contents[0].Key), "taken as stored, not passed over")
		assert.Equal(t, "p/a b", aws.ToString(out.Contents[1].Key))
	})
	t.Run("a cached answer, and the request", func(t *testing.T) {
		page := &s3.ListObjectsV2Output{EncodingType: types.EncodingTypeUrl, Prefix: aws.String("p%2F"),
			Contents: []types.Object{{Key: aws.String("p/a%252B")}}}
		f := &fakeLister{objects: page}
		in := &s3.ListObjectsV2Input{Prefix: aws.String("p/")}
		for range 2 {
			out, err := s3list.Objects(s3list.Objects(f)).ListObjectsV2(ctx, in)
			require.NoError(t, err)
			assert.Equal(t, "p/a%2B", aws.ToString(out.Contents[0].Key), "decoded once")
			assert.Equal(t, "p/", aws.ToString(out.Prefix))
		}
		assert.Equal(t, "p/a%252B", aws.ToString(page.Contents[0].Key), "the client's answer is as it gave it")
		assert.Equal(t, types.EncodingTypeUrl, page.EncodingType)
		assert.Empty(t, in.EncodingType, "the request is as the caller made it")
	})
}

// TestNewListObjectVersionsPaginator decodes each version's and delete
// marker's key, and the markers, so the next page is asked for from the key
// as S3 holds it; version IDs are as S3 gives them.
func TestNewListObjectVersionsPaginator(t *testing.T) {
	f := &fakeLister{versions: &s3.ListObjectVersionsOutput{EncodingType: types.EncodingTypeUrl,
		Prefix: aws.String("p%2F"), KeyMarker: aws.String(""), IsTruncated: aws.Bool(true),
		NextKeyMarker: aws.String("p%2FIcon%0D"), NextVersionIdMarker: aws.String("v+1"),
		Versions:       []types.ObjectVersion{{Key: aws.String("p%2Fa%01b"), VersionId: aws.String("v+1")}},
		DeleteMarkers:  []types.DeleteMarkerEntry{{Key: aws.String("p%2FIcon%0D")}},
		CommonPrefixes: []types.CommonPrefix{{Prefix: aws.String("p%2Fd%01%2F")}}}}
	pages := s3list.NewListObjectVersionsPaginator(f, &s3.ListObjectVersionsInput{Bucket: aws.String("b")})
	page, err := pages.NextPage(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "p/a\x01b", aws.ToString(page.Versions[0].Key))
	assert.Equal(t, "v+1", aws.ToString(page.Versions[0].VersionId))
	assert.Equal(t, "p/Icon\r", aws.ToString(page.DeleteMarkers[0].Key))
	assert.Equal(t, "p/d\x01/", aws.ToString(page.CommonPrefixes[0].Prefix))
	assert.Equal(t, "p/", aws.ToString(page.Prefix))
	require.True(t, pages.HasMorePages())
	_, err = pages.NextPage(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{"", "p/Icon\r"}, f.markers)
	assert.Equal(t, []types.EncodingType{types.EncodingTypeUrl, types.EncodingTypeUrl}, f.asked)

	out, err := s3list.ListObjectVersions(context.Background(), f, &s3.ListObjectVersionsInput{})
	require.NoError(t, err)
	assert.Equal(t, "p/Icon\r", aws.ToString(out.NextKeyMarker))
	assert.Equal(t, "v+1", aws.ToString(out.NextVersionIdMarker), "a version ID isn't a key")
}

// TestListMultipartUploads decodes the markers S3 echoes, and leaves the
// upload ID markers as S3 gives them.
func TestListMultipartUploads(t *testing.T) {
	srv := s3listtest.NewServer(t, nil, []s3listtest.Upload{{Key: "p/a\x01", UploadID: "u1"}, {Key: "p/b\r", UploadID: "u2"}})
	out, err := s3list.ListMultipartUploads(context.Background(), srv.Client(), &s3.ListMultipartUploadsInput{
		Bucket: aws.String("bucket"), KeyMarker: aws.String("p/\x01"), MaxUploads: aws.Int32(1)})
	require.NoError(t, err)
	assert.Equal(t, "p/\x01", aws.ToString(out.KeyMarker))
	assert.Equal(t, "p/a\x01", aws.ToString(out.NextKeyMarker))
	assert.Equal(t, "u1", aws.ToString(out.NextUploadIdMarker))
	require.Len(t, out.Uploads, 1)
	assert.Equal(t, "p/a\x01", aws.ToString(out.Uploads[0].Key))
	q := srv.Requests()[0]
	assert.Equal(t, url.Values{"uploads": {""}, "encoding-type": {"url"}, "key-marker": {"p/\x01"},
		"max-uploads": {"1"}}, q)
}
