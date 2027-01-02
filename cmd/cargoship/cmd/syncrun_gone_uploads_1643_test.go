package cmd

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// delimitedLister answers a "/"-delimited listing with the upload roots it
// holds under the prefix asked for, page roots to a page when page is set,
// as S3 answers 1000 to a page.
type delimitedLister struct {
	roots []string
	page  int
}

func (l delimitedLister) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	out := &s3.ListObjectsV2Output{}
	if aws.ToString(in.Delimiter) != "/" {
		return out, nil
	}
	var under []string
	for _, r := range l.roots {
		if strings.HasPrefix(r, aws.ToString(in.Prefix)) {
			under = append(under, r)
		}
	}
	start := 0
	if tok := aws.ToString(in.ContinuationToken); tok != "" {
		var err error
		if start, err = strconv.Atoi(tok); err != nil {
			return nil, err
		}
	}
	end := len(under)
	if l.page > 0 && start+l.page < end {
		end = start + l.page
		out.IsTruncated = aws.Bool(true)
		out.NextContinuationToken = aws.String(strconv.Itoa(end))
	}
	for _, r := range under[start:end] {
		out.CommonPrefixes = append(out.CommonPrefixes, types.CommonPrefix{Prefix: aws.String(r)})
	}
	return out, nil
}

// HeadObject is a role S3 denies every HEAD to: the listings give ETags,
// so the chain check makes none (#2070).
func (delimitedLister) HeadObject(context.Context, *s3.HeadObjectInput, ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	return nil, &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
}

// TestGoneUploads_ReadsEveryPage pins #1643's review: S3 names at most 1000
// uploads a page, and a loop that read only the first would call every upload
// past those gone, and re-upload the whole dataset every cycle.
func TestGoneUploads_ReadsEveryPage(t *testing.T) {
	const head = "20261206-00000000000000ff"
	cached := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: head, Prefix: "p", Bucket: "b"}
	var roots []string
	for i := range 5 {
		id := fmt.Sprintf("20261206-%016x", i)
		roots = append(roots, "p/uploads/"+id+"/")
		cached.Files = append(cached.Files, manifest.FileEntry{Path: id + ".txt", S3Key: "uploads/" + id + "/files/" + id + ".txt"})
	}
	gone, _, err := goneUploads(context.Background(), delimitedLister{roots: roots, page: 2}, "b", "p", cached, manifestcache.Recorded{}, nil)
	require.NoError(t, err)
	assert.Empty(t, gone, "the uploads on the second and third pages are still there")
}

// deniedLister is a role S3 denies every listing to.
type deniedLister struct{}

func (deniedLister) ListObjectsV2(context.Context, *s3.ListObjectsV2Input, ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	return nil, &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
}

func (deniedLister) HeadObject(context.Context, *s3.HeadObjectInput, ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	return nil, &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
}

// TestGoneUploads_DeniedIsNotGone pins #1643's review: a listing S3 denies is
// an error the cycle can tell is a denial, which it warns about and builds on,
// never an empty listing that reads every upload as gone.
func TestGoneUploads_DeniedIsNotGone(t *testing.T) {
	cached := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "20261206-00000000000000ff", Prefix: "p",
		Files: []manifest.FileEntry{{Path: "a", S3Key: "uploads/20261206-0000000000000001/files/a"}}}
	gone, _, err := goneUploads(context.Background(), deniedLister{}, "b", "p", cached, manifestcache.Recorded{}, nil)
	require.Error(t, err)
	assert.True(t, isAccessDenied(err), "%v", err)
	assert.Empty(t, gone)
}

// TestGoneUploads: an upload whose objects the cached dataset reads is gone
// when no object is under its root (#1643). #3167: one under its root
// before #1012, <prefix>//uploads/<id>/, is under no root a reader reads.
func TestGoneUploads(t *testing.T) {
	const (
		head    = "20261206-000000000000000d"
		kept    = "20261206-000000000000000a"
		slashed = "20261206-000000000000000b"
		deleted = "20261206-000000000000000c"
	)
	cached := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: head, Prefix: "p", Bucket: "b"}
	for _, id := range []string{head, kept, slashed, deleted} {
		cached.Files = append(cached.Files, manifest.FileEntry{Path: id + ".txt", S3Key: "uploads/" + id + "/files/" + id + ".txt"})
	}
	cached.Files = append(cached.Files, manifest.FileEntry{Path: "x", S3Key: "uploads/" + deleted + "/files/x"})
	l := delimitedLister{roots: []string{"p/uploads/" + head + "/", "p/uploads/" + kept + "/", "p//uploads/" + slashed + "/"}}
	gone, _, err := goneUploads(context.Background(), l, "b", "p", cached, manifestcache.Recorded{}, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{slashed, deleted}, gone, "the head's own root is checked elsewhere")

	gone, _, err = goneUploads(context.Background(), delimitedLister{}, "b", "p", &manifest.Manifest{UploadID: head, Prefix: "p"},
		manifestcache.Recorded{}, nil)
	require.NoError(t, err)
	assert.Empty(t, gone, "a dataset with no files reads no upload")
	assert.Equal(t, "upload a", uploadList([]string{"a"}))
	assert.Equal(t, "uploads a, b", uploadList([]string{"a", "b"}))
}
