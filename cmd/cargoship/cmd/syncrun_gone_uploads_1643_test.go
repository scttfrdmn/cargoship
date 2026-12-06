package cmd

import (
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// delimitedLister answers a "/"-delimited listing with the upload roots it
// holds under the prefix asked for.
type delimitedLister struct{ roots []string }

func (l delimitedLister) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	out := &s3.ListObjectsV2Output{}
	if aws.ToString(in.Delimiter) != "/" {
		return out, nil
	}
	for _, r := range l.roots {
		if strings.HasPrefix(r, aws.ToString(in.Prefix)) {
			out.CommonPrefixes = append(out.CommonPrefixes, types.CommonPrefix{Prefix: aws.String(r)})
		}
	}
	return out, nil
}

// TestGoneUploads: an upload whose objects the cached dataset reads is gone
// when no object is under its root in either form (#1643).
func TestGoneUploads(t *testing.T) {
	const (
		head    = "20261206-000000000000000d"
		kept    = "20261206-000000000000000a"
		legacy  = "20261206-000000000000000b"
		deleted = "20261206-000000000000000c"
	)
	cached := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: head, Prefix: "p", Bucket: "b"}
	for _, id := range []string{head, kept, legacy, deleted} {
		cached.Files = append(cached.Files, manifest.FileEntry{Path: id + ".txt", S3Key: "uploads/" + id + "/files/" + id + ".txt"})
	}
	cached.Files = append(cached.Files, manifest.FileEntry{Path: "x", S3Key: "uploads/" + deleted + "/files/x"})
	l := delimitedLister{roots: []string{"p/uploads/" + head + "/", "p/uploads/" + kept + "/", "p//uploads/" + legacy + "/"}}
	gone, err := goneUploads(context.Background(), l, "b", "p", cached)
	require.NoError(t, err)
	assert.Equal(t, []string{deleted}, gone, "the head's own root is checked elsewhere; a pre-#1012 root still holds its objects")

	gone, err = goneUploads(context.Background(), delimitedLister{}, "b", "p", &manifest.Manifest{UploadID: head, Prefix: "p"})
	require.NoError(t, err)
	assert.Empty(t, gone, "a dataset with no files reads no upload")
	assert.Equal(t, "upload a", uploadList([]string{"a"}))
	assert.Equal(t, "uploads a, b", uploadList([]string{"a", "b"}))
}
