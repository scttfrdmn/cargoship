package manifest

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/scttfrdmn/cargoship/internal/floor"
)

// TestNewUploadID pins #1436's upload ID: the UTC date and 64 random bits.
func TestNewUploadID(t *testing.T) {
	re := regexp.MustCompile(`^20261203-[0-9a-f]{16}$`)
	// 2026-12-03 22:59 UTC, given in another zone whose date is the 4th.
	now := time.Date(2026, 12, 4, 3, 59, 0, 0, time.FixedZone("x", 5*3600))
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		id, err := NewUploadID(now)
		if err != nil {
			t.Fatal(err)
		}
		if !re.MatchString(id) {
			t.Fatalf("NewUploadID = %q, want the UTC date and 16 hex digits", id)
		}
		if seen[id] {
			t.Fatalf("NewUploadID repeated %q", id)
		}
		seen[id] = true
	}
}

// listedKeys is an S3 listing of keys for RefuseUsedUploadID.
type listedKeys struct {
	keys []string
	err  error
}

func (l listedKeys) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	if l.err != nil {
		return nil, l.err
	}
	out := &s3.ListObjectsV2Output{}
	for _, k := range l.keys {
		if strings.HasPrefix(k, aws.ToString(in.Prefix)) && len(out.Contents) < int(aws.ToInt32(in.MaxKeys)) {
			out.Contents = append(out.Contents, types.Object{Key: aws.String(k)})
		}
	}
	return out, nil
}

// TestRefuseUsedUploadID pins #1436's check before an upload's first write:
// anything under uploads/<id>/ means the ID is in use, of an ID of either
// length; a failed check refuses too, but an identity that may not list the
// prefix goes ahead. #3167: an ID in use where a release before v0.58.0
// stored an upload and no release since reads it is refused as the format
// floor refuses what such a release wrote. #3251 delta review: so is one in
// use under another spelling of the prefix, where such a release wrote
// under whichever spelling it was given: the check makes the one look
// (CheckOldLayouts).
func TestRefuseUsedUploadID(t *testing.T) {
	const old, cur = "20261203-a1b2c3d4", "20261203-a1b2c3d4e5f60718"
	for _, tc := range []struct {
		name, prefix, id string
		keys             []string
		listErr          error
		want             string // "" = no error
	}{
		{name: "unused", prefix: "p", id: cur, keys: []string{"p/uploads/" + old + "/manifest.json.gz"}},
		{name: "an old-form ID in use", prefix: "p", id: old, keys: []string{"p/uploads/" + old + "/shard-0/chunk-0.tar.zst"}, want: "already in use"},
		{name: "in use", prefix: "p", id: cur, keys: []string{"p/uploads/" + cur + "/files/a.txt"}, want: "already in use"},
		{name: "in use at the bucket root", id: cur, keys: []string{"uploads/" + cur + "/manifest.json.gz"}, want: "already in use"},
		{name: "in use where a writer before #1012 stored it", prefix: "p", id: cur,
			keys: []string{"p//uploads/" + cur + "/manifest.json.gz"}, want: "p//uploads/" + cur + "/manifest.json.gz"},
		{name: "in use where a release before v0.44.0 stored it", prefix: "p", id: cur,
			keys: []string{"/p/uploads/" + cur + "/files/a.txt"}, want: "/p/uploads/" + cur + "/files/a.txt"},
		{name: "in use where its sync stored it", prefix: "p", id: cur,
			keys: []string{"/p//uploads/" + cur + "/manifest.json.gz"}, want: "/p//uploads/" + cur + "/manifest.json.gz"},
		{name: "in use at the bucket root where a writer before #1012 stored it", id: cur,
			keys: []string{"/uploads/" + cur + "/manifest.json.gz"}, want: "/uploads/" + cur + "/manifest.json.gz"},
		{name: "in use under another spelling of the prefix", prefix: "x/y", id: cur,
			keys: []string{"x//y/uploads/" + cur + "/manifest.json.gz"}, want: "x//y/uploads/" + cur + "/manifest.json.gz"},
		{name: "its files in use under another spelling of the prefix", prefix: "x/y", id: cur,
			keys: []string{"./x/y/uploads/" + cur + "/files/a.txt"}, want: "./x/y/uploads/" + cur + "/files/a.txt"},
		{name: "another ID under another spelling of the prefix", prefix: "x/y", id: cur,
			keys: []string{"x//y/uploads/" + old + "/manifest.json.gz", "x/./y/uploads/" + old + "/files/a.txt"}},
		{name: "another ID where a release before v0.58.0 stored it", prefix: "p", id: cur,
			keys: []string{"p//uploads/" + old + "/manifest.json.gz", "/p/uploads/" + old + "/manifest.json.gz"}},
		{name: "an ID that is a prefix of one in use", prefix: "p", id: old, keys: []string{"p/uploads/" + cur + "/manifest.json.gz"}},
		{name: "the check fails", prefix: "p", id: cur, listErr: errors.New("connection reset"), want: "check that upload ID"},
		{name: "an identity that may not list", prefix: "p", id: cur,
			listErr: &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := RefuseUsedUploadID(context.Background(), listedKeys{keys: tc.keys, err: tc.listErr}, "b", tc.prefix, tc.id)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("RefuseUsedUploadID = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("RefuseUsedUploadID = %v, want an error containing %q", err, tc.want)
			}
			// #3167: one a release before v0.58.0 stored is the floor's
			// refusal, whose way on is the new ID.
			if strings.Contains(tc.want, "//") || strings.HasPrefix(tc.want, "/") || strings.HasPrefix(tc.want, "./") {
				if !floor.Refused(err) || !strings.Contains(err.Error(), floor.Message) ||
					!strings.Contains(err.Error(), "already in use") ||
					!strings.HasSuffix(err.Error(), "; a new upload draws a new ID, so run it again") {
					t.Fatalf("RefuseUsedUploadID = %v, want the floor's refusal of the ID in use", err)
				}
			}
		})
	}
}
