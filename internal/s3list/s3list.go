// Package s3list makes S3 listings that give back every key as S3 holds it.
//
// S3 lists keys in XML 1.0 unless a listing asks for them URL-encoded
// (EncodingType url), and XML 1.0 can't carry every character a key can
// hold (#2610). A C0 control character, such as U+0001 in a file's name,
// makes the SDK's XML decoder refuse the whole page, so one such object
// fails every listing of its prefix. A CR is read as an LF, so macOS's
// "Icon\r" is listed as "Icon\n", a key S3 doesn't hold: a caller that
// deletes it is answered that it is gone, and books it so, while the real
// object stays, billed.
//
// Each listing here asks for its keys URL-encoded, and decodes every field
// of the answer S3 encodes, so a caller compares, deletes and books the keys
// S3 holds. A paginator over one sends the next page's markers decoded, as
// S3 takes them. TestNoRawListings fails on a listing in the module made
// another way.
package s3list

import (
	"context"
	"net/url"
	"slices"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// ListObjectsV2 is c's ListObjectsV2 of in, its keys asked for URL-encoded
// and decoded (Objects).
func ListObjectsV2(ctx context.Context, c s3.ListObjectsV2APIClient, in *s3.ListObjectsV2Input,
	opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	return Objects(c).ListObjectsV2(ctx, in, opts...)
}

// NewListObjectsV2Paginator is s3.NewListObjectsV2Paginator over Objects(c).
func NewListObjectsV2Paginator(c s3.ListObjectsV2APIClient, in *s3.ListObjectsV2Input,
	opts ...func(*s3.ListObjectsV2PaginatorOptions)) *s3.ListObjectsV2Paginator {
	return s3.NewListObjectsV2Paginator(Objects(c), in, opts...)
}

// ListMultipartUploads is c's ListMultipartUploads of in, its keys asked for
// URL-encoded and decoded (Uploads).
func ListMultipartUploads(ctx context.Context, c s3.ListMultipartUploadsAPIClient, in *s3.ListMultipartUploadsInput,
	opts ...func(*s3.Options)) (*s3.ListMultipartUploadsOutput, error) {
	return Uploads(c).ListMultipartUploads(ctx, in, opts...)
}

// NewListMultipartUploadsPaginator is s3.NewListMultipartUploadsPaginator
// over Uploads(c).
func NewListMultipartUploadsPaginator(c s3.ListMultipartUploadsAPIClient, in *s3.ListMultipartUploadsInput,
	opts ...func(*s3.ListMultipartUploadsPaginatorOptions)) *s3.ListMultipartUploadsPaginator {
	return s3.NewListMultipartUploadsPaginator(Uploads(c), in, opts...)
}

// ListObjectVersions is c's ListObjectVersions of in, its keys asked for
// URL-encoded and decoded (Versions).
func ListObjectVersions(ctx context.Context, c s3.ListObjectVersionsAPIClient, in *s3.ListObjectVersionsInput,
	opts ...func(*s3.Options)) (*s3.ListObjectVersionsOutput, error) {
	return Versions(c).ListObjectVersions(ctx, in, opts...)
}

// NewListObjectVersionsPaginator is s3.NewListObjectVersionsPaginator over
// Versions(c).
func NewListObjectVersionsPaginator(c s3.ListObjectVersionsAPIClient, in *s3.ListObjectVersionsInput,
	opts ...func(*s3.ListObjectVersionsPaginatorOptions)) *s3.ListObjectVersionsPaginator {
	return s3.NewListObjectVersionsPaginator(Versions(c), in, opts...)
}

// Objects returns c with a ListObjectsV2 that asks for the keys URL-encoded,
// whatever its input asks, and decodes the answer where S3 says it encoded
// it: each object's key, and the Prefix, Delimiter, StartAfter and common
// prefixes it echoes. The answer it returns says no encoding, so code that
// decodes what S3 says it encoded doesn't decode it again. It doesn't change
// the input or the answer c gives, which a caching client may keep.
func Objects(c s3.ListObjectsV2APIClient) s3.ListObjectsV2APIClient {
	if o, ok := c.(objects); ok {
		return o
	}
	return objects{c}
}

// Uploads returns c with a ListMultipartUploads that asks for the keys
// URL-encoded, as Objects does: each upload's key, and the Prefix,
// Delimiter, KeyMarker, NextKeyMarker and common prefixes it echoes, are
// decoded. Upload IDs and their markers are as S3 gives them: S3 encodes
// only keys.
func Uploads(c s3.ListMultipartUploadsAPIClient) s3.ListMultipartUploadsAPIClient {
	if u, ok := c.(uploads); ok {
		return u
	}
	return uploads{c}
}

// Versions returns c with a ListObjectVersions that asks for the keys
// URL-encoded, as Objects does: each version's and delete marker's key, and
// the Prefix, Delimiter, KeyMarker, NextKeyMarker and common prefixes it
// echoes, are decoded. Version IDs and their markers are as S3 gives them.
func Versions(c s3.ListObjectVersionsAPIClient) s3.ListObjectVersionsAPIClient {
	if v, ok := c.(versions); ok {
		return v
	}
	return versions{c}
}

type objects struct{ c s3.ListObjectsV2APIClient }

func (o objects) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input,
	opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	var req s3.ListObjectsV2Input
	if in != nil {
		req = *in
	}
	req.EncodingType = types.EncodingTypeUrl
	out, err := o.c.ListObjectsV2(ctx, &req, opts...)
	if err != nil || out == nil || out.EncodingType != types.EncodingTypeUrl {
		return out, err
	}
	d := *out
	d.EncodingType = ""
	d.Prefix, d.Delimiter, d.StartAfter = decode(out.Prefix), decode(out.Delimiter), decode(out.StartAfter)
	d.Contents = slices.Clone(out.Contents)
	for i := range d.Contents {
		d.Contents[i].Key = decode(d.Contents[i].Key)
	}
	d.CommonPrefixes = commonPrefixes(out.CommonPrefixes)
	return &d, nil
}

type uploads struct {
	c s3.ListMultipartUploadsAPIClient
}

func (u uploads) ListMultipartUploads(ctx context.Context, in *s3.ListMultipartUploadsInput,
	opts ...func(*s3.Options)) (*s3.ListMultipartUploadsOutput, error) {
	var req s3.ListMultipartUploadsInput
	if in != nil {
		req = *in
	}
	req.EncodingType = types.EncodingTypeUrl
	out, err := u.c.ListMultipartUploads(ctx, &req, opts...)
	if err != nil || out == nil || out.EncodingType != types.EncodingTypeUrl {
		return out, err
	}
	d := *out
	d.EncodingType = ""
	d.Prefix, d.Delimiter = decode(out.Prefix), decode(out.Delimiter)
	d.KeyMarker, d.NextKeyMarker = decode(out.KeyMarker), decode(out.NextKeyMarker)
	d.Uploads = slices.Clone(out.Uploads)
	for i := range d.Uploads {
		d.Uploads[i].Key = decode(d.Uploads[i].Key)
	}
	d.CommonPrefixes = commonPrefixes(out.CommonPrefixes)
	return &d, nil
}

type versions struct {
	c s3.ListObjectVersionsAPIClient
}

func (v versions) ListObjectVersions(ctx context.Context, in *s3.ListObjectVersionsInput,
	opts ...func(*s3.Options)) (*s3.ListObjectVersionsOutput, error) {
	var req s3.ListObjectVersionsInput
	if in != nil {
		req = *in
	}
	req.EncodingType = types.EncodingTypeUrl
	out, err := v.c.ListObjectVersions(ctx, &req, opts...)
	if err != nil || out == nil || out.EncodingType != types.EncodingTypeUrl {
		return out, err
	}
	d := *out
	d.EncodingType = ""
	d.Prefix, d.Delimiter = decode(out.Prefix), decode(out.Delimiter)
	d.KeyMarker, d.NextKeyMarker = decode(out.KeyMarker), decode(out.NextKeyMarker)
	d.Versions = slices.Clone(out.Versions)
	for i := range d.Versions {
		d.Versions[i].Key = decode(d.Versions[i].Key)
	}
	d.DeleteMarkers = slices.Clone(out.DeleteMarkers)
	for i := range d.DeleteMarkers {
		d.DeleteMarkers[i].Key = decode(d.DeleteMarkers[i].Key)
	}
	d.CommonPrefixes = commonPrefixes(out.CommonPrefixes)
	return &d, nil
}

// commonPrefixes returns a copy of ps with each prefix decoded.
func commonPrefixes(ps []types.CommonPrefix) []types.CommonPrefix {
	ps = slices.Clone(ps)
	for i := range ps {
		ps[i].Prefix = decode(ps[i].Prefix)
	}
	return ps
}

// decode returns s URL-decoded, as S3 encodes a key, a space as "+"
// (url.QueryUnescape), as listStoredSizes decodes it (#2270). A value that
// doesn't decode is returned as it is: S3 encodes "%" as "%25", so only a
// store that echoes the encoding without encoding the keys gives one, and it
// is then the key as stored (#2403 review round 6, nit 2). Left out, it was
// an object a delete or a sweep didn't remove, and a reconcile didn't count.
func decode(s *string) *string {
	if s == nil {
		return nil
	}
	d, err := url.QueryUnescape(*s)
	if err != nil {
		return s
	}
	return &d
}
