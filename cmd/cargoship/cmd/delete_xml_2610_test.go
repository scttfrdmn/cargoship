package cmd

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/s3list/s3listtest"
)

// TestExistingObjects_KeysXMLCantCarry pins #2610 in delete's look for the
// objects a manifest names (existingObjects). Its listings asked for the
// keys as XML 1.0 carries them, through the SDK's decoder (s3listtest). A
// file named with a control character, as a\x01b, failed the listing of its
// upload's root, so delete refused the upload. A CR was read as an LF, so
// files/Icon\r was taken for gone: delete left it, billed, and deleted the
// manifest that names it.
func TestExistingObjects_KeysXMLCantCarry(t *testing.T) {
	keys := []string{
		"p/uploads/u/files/Icon\r",        // in the upload's root
		"p/uploads/u/files/a\x01b",        // in the upload's root
		"p/uploads/u/shard-0/chunk-0.tar", // in the upload's root
		"elsewhere/Icon\r",                // looked for on its own
		"elsewhere/a\x01b",                // looked for on its own
	}
	for _, tc := range []struct {
		name string
		keys []string
	}{
		{name: "a CR", keys: []string{keys[0], keys[2], keys[3]}},
		{name: "a control character", keys: []string{keys[1], keys[2], keys[4]}},
		{name: "both", keys: keys},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var objs []s3listtest.Object
			want := existingSet{}
			for i, k := range tc.keys {
				objs = append(objs, s3listtest.Object{Key: k, Size: int64(10 + i)})
				want[k] = int64(10 + i)
			}
			objs = append(objs, s3listtest.Object{Key: "p/uploads/u/files/Icon\n", Size: 99}) // another file
			srv := s3listtest.NewServer(t, objs, nil)
			found, listed, err := existingObjects(context.Background(), srv.Client(), "bucket", "p", tc.keys, nil)
			require.NoError(t, err)
			assert.Equal(t, want, found, "each object at its own key, with its own size")
			for _, k := range tc.keys {
				if k[0] == 'p' {
					assert.Contains(t, listed, k)
				}
			}
			assert.Equal(t, int64(99), listed["p/uploads/u/files/Icon\n"])
		})
	}
}

// TestListUploadManifestState_AFileNameXMLCantCarry: one file of a direct
// upload named with a control character failed the listing of the upload's
// root, which delete makes of every upload it deletes, so delete refused
// the upload (#2610).
func TestListUploadManifestState_AFileNameXMLCantCarry(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	srv := s3listtest.NewServer(t, []s3listtest.Object{
		{Key: "p/uploads/u/manifest.json.gz", Size: 1, LastModified: at},
		{Key: "p/uploads/u/files/a\x01b", Size: 1, LastModified: at.Add(time.Hour)},
	}, nil)
	st, err := listUploadManifestState(context.Background(), srv.Client(), "bucket", "p", "u")
	require.NoError(t, err)
	assert.True(t, st.final)
	assert.Equal(t, at.Add(time.Hour), st.written.UTC())
}

// xmlMultipart lists srv's multipart uploads in the XML real S3 sends, and
// answers a ListParts or an abort as S3 does: NoSuchUpload for an upload
// named by another key.
type xmlMultipart struct {
	list    *s3.Client
	uploads []s3listtest.Upload
	aborted []string
}

func (x *xmlMultipart) ListMultipartUploads(ctx context.Context, in *s3.ListMultipartUploadsInput,
	opts ...func(*s3.Options)) (*s3.ListMultipartUploadsOutput, error) {
	return x.list.ListMultipartUploads(ctx, in, opts...)
}

func (x *xmlMultipart) held(key, id *string) bool {
	return slices.ContainsFunc(x.uploads, func(u s3listtest.Upload) bool {
		return u.Key == aws.ToString(key) && u.UploadID == aws.ToString(id)
	})
}

func (x *xmlMultipart) ListParts(_ context.Context, in *s3.ListPartsInput, _ ...func(*s3.Options)) (*s3.ListPartsOutput, error) {
	if !x.held(in.Key, in.UploadId) {
		return nil, &types.NoSuchUpload{}
	}
	return &s3.ListPartsOutput{Parts: []types.Part{{PartNumber: aws.Int32(1), Size: aws.Int64(5),
		LastModified: aws.Time(time.Now().Add(-time.Minute))}}}, nil
}

func (x *xmlMultipart) AbortMultipartUpload(_ context.Context, in *s3.AbortMultipartUploadInput,
	_ ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error) {
	if !x.held(in.Key, in.UploadId) {
		return nil, &types.NoSuchUpload{}
	}
	x.aborted = append(x.aborted, aws.ToString(in.UploadId))
	return &s3.AbortMultipartUploadOutput{}, nil
}

// TestListOpenUploads_KeysXMLCantCarry pins #2610 in delete's listing of the
// multipart uploads in progress under an upload. A control character in a
// key failed it, so delete refused the upload. A CR was read as an LF, so
// the parts of the upload of Icon\r were asked for by Icon\n, which S3
// answers NoSuchUpload: delete took the upload for one completed since, so
// not for one still storing a chunk, and aborted it by the wrong key.
func TestListOpenUploads_KeysXMLCantCarry(t *testing.T) {
	for _, key := range []string{"p/uploads/u/shard-0/Icon\r", "p/uploads/u/shard-0/a\x01b"} {
		t.Run(key, func(t *testing.T) {
			ups := []s3listtest.Upload{{Key: key, UploadID: "up-1", Initiated: time.Now().Add(-2 * time.Hour)}}
			x := &xmlMultipart{list: s3listtest.NewServer(t, nil, ups).Client(), uploads: ups}
			st, err := listOpenUploads(context.Background(), x, "bucket", "p", "u")
			require.NoError(t, err)
			assert.Empty(t, st.stale, "it received a part a minute ago, so a run may still be storing it")
			assert.Equal(t, key, st.activeKey)
		})
	}
}
