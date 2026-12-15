package pipeline

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// xmlLister answers ListObjectsV2 with keys as S3 does: a listing that asks
// for them URL-encoded gets them so, and one that doesn't fails on a key
// XML 1.0 can't carry, as the SDK fails to parse S3's answer.
type xmlLister struct {
	keys     []string
	encoding []types.EncodingType // each listing's, in order
}

func (l *xmlLister) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	l.encoding = append(l.encoding, in.EncodingType)
	out := &s3.ListObjectsV2Output{EncodingType: in.EncodingType}
	for _, k := range l.keys {
		if !strings.HasPrefix(k, aws.ToString(in.Prefix)) {
			continue
		}
		if in.EncodingType == types.EncodingTypeUrl {
			k = url.QueryEscape(k)
		} else if strings.ContainsFunc(k, func(r rune) bool { return r < 0x20 && r != '\t' && r != '\n' && r != '\r' }) {
			return nil, errors.New("XML syntax error on line 1: illegal character code U+0001")
		}
		out.Contents = append(out.Contents, types.Object{Key: aws.String(k)})
	}
	return out, nil
}

// TestListedTransferMode_AFileNameXMLCantCarry pins the #2403 review's round
// 5, nit 2. The mode listing asked for the upload's keys as XML carries them,
// so one file named with a character XML 1.0 can't carry, such as U+0001,
// failed it: `create upload --resume` with chunk flags then exited 1, saying
// to fix the listing, and without them the pipeline chose the mode afresh
// (#1359), which can leave a direct upload's objects named by no manifest. It
// lists them URL-encoded, as the class and key checks do, and decodes them.
func TestListedTransferMode_AFileNameXMLCantCarry(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		prefix string
		keys   []string
		want   string
	}{
		{name: "direct", prefix: "p", keys: []string{"p/uploads/u/files/\x01a.txt"}, want: resume.TransferModeDirect},
		{name: "chunked", prefix: "p", keys: []string{"p/uploads/u/shard-0/chunk-0.tar.zst", "p/uploads/u/\x01"},
			want: resume.TransferModeChunked},
		{name: "a key that decodes to a file", prefix: "p", keys: []string{"p/uploads/u/files/a%2Bb c.txt"},
			want: resume.TransferModeDirect},
		{name: "direct, under the prefix cleaned", prefix: "x//y", keys: []string{"x/y/uploads/u/files/\x01a.txt"},
			want: resume.TransferModeDirect},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := &xmlLister{keys: tc.keys}
			mode, err := ListedTransferMode(ctx, l, "b", tc.prefix, "u")
			require.NoError(t, err)
			assert.Equal(t, tc.want, mode)
			for i, enc := range l.encoding {
				assert.Equal(t, types.EncodingTypeUrl, enc, "listing %d is URL-encoded", i)
			}
		})
	}
}
