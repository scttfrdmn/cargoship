package manifest

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rootedLister answers a ListObjectsV2 with the keys of objects under its
// Prefix, or with err, and records each Prefix it was asked for.
type rootedLister struct {
	objects []string
	err     error
	asked   []string
}

func (l *rootedLister) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	l.asked = append(l.asked, aws.ToString(in.Prefix))
	if l.err != nil {
		return nil, l.err
	}
	out := &s3.ListObjectsV2Output{}
	for _, k := range l.objects {
		if len(k) >= len(aws.ToString(in.Prefix)) && k[:len(aws.ToString(in.Prefix))] == aws.ToString(in.Prefix) {
			out.Contents = append(out.Contents, s3types.Object{Key: aws.String(k)})
		}
	}
	return out, nil
}

// TestHeldRooted pins the predicate of the #2139 review of 7f3f385a (M1): a
// manifest that records "/x", read from x, is held rooted when a listing
// finds an object under /x/uploads/<id>/, or fails. One the listing finds
// nothing for was moved to the current layout, and NewObjectKeys reads it
// under x then, as before #2132. No other manifest is listed for.
func TestHeldRooted(t *testing.T) {
	const chunk = "uploads/u/shard-0/chunk-0.tar.zst"
	denied := errors.New("AccessDenied")
	for _, tc := range []struct {
		name, recorded, read string
		objects              []string
		err                  error
		held, listed         bool
		asked                []string // the roots listed, when not /x/uploads/u/ alone
		key                  string   // where NewObjectKeys(m, read) reads chunk afterwards
	}{
		{name: "rooted, with an object there", recorded: "/x", read: "x", objects: []string{"/x/" + chunk},
			held: true, listed: true, key: "/x/" + chunk},
		{name: "rooted, read by its slashed URL", recorded: "/x", read: "/x", objects: []string{"/x/" + chunk},
			held: true, listed: true, key: "/x/" + chunk},
		{name: "moved: nothing there", recorded: "/x", read: "x", objects: []string{"x/" + chunk},
			listed: true, key: "x/" + chunk},
		{name: "the listing fails", recorded: "/x", read: "x", err: denied, held: true, listed: true, key: "/x/" + chunk},
		{name: "a copy read from y", recorded: "/x", read: "y", objects: []string{"/x/" + chunk}, key: "y/" + chunk},
		{name: "not rooted", recorded: "x", read: "x", objects: []string{"/x/" + chunk}, key: "x/" + chunk},
		// #2545: "/x/", which a sync before v0.44.0 recorded for s3://b//x/,
		// stored under /x//uploads/u/. path.Join cleans that root to
		// /x/uploads/u/ (RootedCleanedRoot), listed after it.
		{name: "a prefix ending in /", recorded: "/x/", read: "x", objects: []string{"/x//" + chunk}, held: true,
			listed: true, asked: []string{"/x//uploads/u/"}, key: "/x//" + chunk},
		{name: "a prefix ending in /, moved", recorded: "/x/", read: "x", objects: []string{"x/" + chunk}, listed: true,
			asked: []string{"/x//uploads/u/", "/x/uploads/u/"}, key: "x/" + chunk},
		{name: "a prefix ending in /, the listing fails", recorded: "/x/", read: "x", err: denied, held: true,
			listed: true, asked: []string{"/x//uploads/u/"}, key: "/x//" + chunk},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &Manifest{Version: ManifestVersion, UploadID: "u", Bucket: "b", Prefix: tc.recorded,
				Chunks: []ChunkEntry{{S3Key: chunk}}}
			l := &rootedLister{objects: tc.objects, err: tc.err}
			held, err := HeldRooted(context.Background(), l, "b", tc.read, m)
			assert.Equal(t, tc.held, held)
			asked := []string{"/x/uploads/u/"}
			if tc.asked != nil {
				asked = tc.asked
			}
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
				assert.Contains(t, err.Error(), "s3://b/"+asked[0])
			} else {
				require.NoError(t, err)
			}
			if tc.listed {
				assert.Equal(t, asked, l.asked, "a listing of its rooted roots, until one holds an object")
			} else {
				assert.Empty(t, l.asked, "no listing")
			}
			assert.Equal(t, tc.key, NewObjectKeys(m, tc.read).Key(chunk))

			// A merged view takes the mark with the newest version.
			assert.Equal(t, tc.key, NewObjectKeys(MergeChain([]*Manifest{m}), tc.read).Key(chunk), "merged")
			held, err = HeldRooted(context.Background(), l, "b", tc.read, m)
			assert.Equal(t, tc.held, held, "again")
			assert.Equal(t, tc.err != nil, err != nil, "again")
		})
	}
}
