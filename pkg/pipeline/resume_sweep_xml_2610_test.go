package pipeline

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/s3list/s3listtest"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// xmlSweep is fakeSweep with its listings answered in the XML real S3 sends
// (s3listtest), through the SDK's own decoder: a key holding a control
// character fails a page that doesn't ask for its keys URL-encoded, and a
// CR in one is read as an LF (#2610). As S3 does, it answers NoSuchUpload to
// a multipart call that names an upload by another key.
type xmlSweep struct {
	*fakeSweep
	list *s3.Client
}

// newXMLSweep returns an xmlSweep of objects and of uploads, each with a
// part dated at.
func newXMLSweep(t *testing.T, objects []types.Object, uploads []types.MultipartUpload, at time.Time) xmlSweep {
	t.Helper()
	var objs []s3listtest.Object
	for _, o := range objects {
		objs = append(objs, s3listtest.Object{Key: aws.ToString(o.Key), Size: aws.ToInt64(o.Size),
			LastModified: aws.ToTime(o.LastModified)})
	}
	var ups []s3listtest.Upload
	parts := map[string][]types.Part{}
	for _, u := range uploads {
		ups = append(ups, s3listtest.Upload{Key: aws.ToString(u.Key), UploadID: aws.ToString(u.UploadId),
			Initiated: aws.ToTime(u.Initiated)})
		parts[aws.ToString(u.UploadId)] = []types.Part{part(7, at)}
	}
	return xmlSweep{fakeSweep: &fakeSweep{objects: objects, uploads: uploads, parts: parts},
		list: s3listtest.NewServer(t, objs, ups).Client()}
}

func (x xmlSweep) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (
	*s3.ListObjectsV2Output, error) {
	return x.list.ListObjectsV2(ctx, in, opts...)
}

func (x xmlSweep) ListMultipartUploads(ctx context.Context, in *s3.ListMultipartUploadsInput,
	opts ...func(*s3.Options)) (*s3.ListMultipartUploadsOutput, error) {
	return x.list.ListMultipartUploads(ctx, in, opts...)
}

// heldUpload reports whether S3 holds upload id at key.
func (x xmlSweep) heldUpload(key, id *string) bool {
	return slices.ContainsFunc(x.uploads, func(u types.MultipartUpload) bool {
		return aws.ToString(u.UploadId) == aws.ToString(id) && aws.ToString(u.Key) == aws.ToString(key)
	})
}

func (x xmlSweep) ListParts(ctx context.Context, in *s3.ListPartsInput, opts ...func(*s3.Options)) (*s3.ListPartsOutput, error) {
	if !x.heldUpload(in.Key, in.UploadId) {
		return nil, &types.NoSuchUpload{}
	}
	return x.fakeSweep.ListParts(ctx, in, opts...)
}

func (x xmlSweep) AbortMultipartUpload(ctx context.Context, in *s3.AbortMultipartUploadInput,
	opts ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error) {
	if !x.heldUpload(in.Key, in.UploadId) {
		return nil, &types.NoSuchUpload{}
	}
	return x.fakeSweep.AbortMultipartUpload(ctx, in, opts...)
}

// TestSweepWith_KeysXMLCantCarry pins #2610 in a resume's sweep. Its
// listings asked for the keys as XML 1.0 carries them. One file of a direct
// upload named with a control character, as a\x01b, failed the listing of
// the upload's root, so the sweep said what a stopped run left stays, and
// the budget didn't count it. A CR was read as an LF, so the sweep deleted
// files/Icon\n, a key S3 doesn't hold, said it removed it, and booked it,
// and the stopped run's files/Icon\r stayed, billed; beside a file of the
// upload's own named Icon\n, the stopped run's was taken for that one, and
// kept. The open multipart upload of one was aborted by the wrong key,
// which S3 refuses.
func TestSweepWith_KeysXMLCantCarry(t *testing.T) {
	now := time.Now()
	old := now.Add(-time.Hour)
	for _, tc := range []struct {
		name  string
		named []string // the files the manifest names, and S3 holds
		left  []string // the files a stopped run left
		open  []string // the multipart uploads it left open
	}{
		{name: "a CR", named: []string{"kept\r"}, left: []string{"Icon\r"}, open: []string{"big\r"}},
		{name: "a control character", named: []string{"kept"}, left: []string{"a\x01b"}, open: []string{"big\x01"}},
		{name: "a CR beside an LF", named: []string{"Icon\n"}, left: []string{"Icon\r"}, open: []string{"big\r"}},
	} {
		for _, prefix := range []string{"p", "x//y"} {
			t.Run(tc.name+" under "+prefix, func(t *testing.T) {
				root := manifest.UploadKey(prefix, "u", "")
				m := &manifest.Manifest{}
				var objs []types.Object
				for _, n := range tc.named {
					m.Files = append(m.Files, manifest.FileEntry{Path: n, S3Key: root + "files/" + n, ObjectETag: "e", Mode: new(uint32(0o644))})
					objs = append(objs, object(root+"files/"+n, 1, old))
				}
				var wantDeleted []string
				for _, n := range tc.left {
					objs = append(objs, object(root+"files/"+n, 10, old))
					wantDeleted = append(wantDeleted, root+"files/"+n)
				}
				var ups []types.MultipartUpload
				var wantAborted []string
				for i, n := range tc.open {
					id := fmt.Sprintf("open-%d", i)
					ups = append(ups, mpu(root+"files/"+n, id, old))
					wantAborted = append(wantAborted, id)
				}
				x := newXMLSweep(t, objs, ups, old)
				p := sweepPipeline(now)
				p.config.S3Prefix = prefix
				p.multiPrefixUploader = &S3MultiPrefixUploaderStage{}
				stderr := captureStderr(t, func() { p.sweepWith(context.Background(), x, m) })
				sort.Strings(x.deleted)
				assert.Equal(t, wantDeleted, x.deleted, "the stopped run's files, at their keys, and nothing else")
				assert.Equal(t, wantAborted, x.aborted)
				assert.Equal(t, int64(len(tc.left)), p.swept.Objects, "what it booked as deleted")
				assert.Equal(t, int64(len(tc.open)), p.swept.Uploads)
				assert.NotContains(t, stderr, "Could not")
				assert.Empty(t, p.undeleted)
			})
		}
	}
}

// TestManifestIDs_AFileNameXMLCantCarry pins #2610's first effect: one file
// named with a control character in any direct upload of a dataset failed
// the listing of the dataset's uploads/, files included, and with it every
// resume in the dataset.
func TestManifestIDs_AFileNameXMLCantCarry(t *testing.T) {
	srv := s3listtest.NewServer(t, s3listtest.Keys(
		"p/uploads/u1/manifest.json.gz",
		"p/uploads/u1/files/a\x01b",
		"p/uploads/u2/manifest.partial.json.gz",
		"p/uploads/u2/files/Icon\r",
	), nil)
	finals, partials, err := manifestIDs(context.Background(), srv.Client(), "bucket", "p")
	require.NoError(t, err)
	assert.Equal(t, []listedManifest{{id: "u1"}}, finals)
	assert.Equal(t, []listedManifest{{id: "u2"}}, partials)
}
