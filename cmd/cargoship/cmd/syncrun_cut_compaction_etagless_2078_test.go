package cmd

import (
	"context"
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

// fixedHead2083 is a store whose HEADs answer with out.
type fixedHead2083 struct{ out *s3.HeadObjectOutput }

func (f fixedHead2083) HeadObject(context.Context, *s3.HeadObjectInput, ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	return f.out, nil
}

// listed2083 is a store whose listing of a prefix gives each of its objects
// under it, with no delimiter.
type listed2083 []types.Object

func (l listed2083) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	out := &s3.ListObjectsV2Output{}
	for _, o := range l {
		if strings.HasPrefix(aws.ToString(o.Key), aws.ToString(in.Prefix)) {
			out.Contents = append(out.Contents, o)
		}
	}
	return out, nil
}

// requireHeadSinceListing asserts what l.head of k, a final manifest of
// version id listed at 10 bytes with no ETag, makes of a HEAD that answers
// with size and modified: with refused "", that it records the HEAD's ETag,
// and otherwise that it refuses the HEAD as a rewrite of id, saying refused,
// and records no ETag.
func requireHeadSinceListing(t *testing.T, l *expiredListing, id, k string, size int64, modified time.Time,
	refused string) {
	t.Helper()
	head := fixedHead2083{&s3.HeadObjectOutput{ETag: aws.String(`"h"`), ContentLength: aws.Int64(size),
		LastModified: aws.Time(modified)}}
	err := l.head(context.Background(), head, "b", id, k)
	if refused == "" {
		require.NoError(t, err)
		assert.Equal(t, `"h"`, l.etag(k))
		return
	}
	var changed *parentChangedError
	require.ErrorAs(t, err, &changed)
	assert.Equal(t, id, changed.uploadID)
	assert.Contains(t, err.Error(), "(upload "+id+") was rewritten")
	assert.Contains(t, err.Error(), refused)
	assert.Empty(t, l.etag(k), "the HEAD's ETag isn't the manifest listed")
}

// TestExpiredListing_HeadSinceListing pins #2083's merge review, L1, on the
// chain check's listing (newChainListing): a HEAD of a manifest it listed
// with no ETag that shows the manifest rewritten since, by another size, or
// by a time last modified more than a second after the one listed, is
// refused, and its ETag isn't the manifest's. One that doesn't is the ETag
// recorded.
func TestExpiredListing_HeadSinceListing(t *testing.T) {
	const id, k = "v", "p/uploads/v/manifest.json.gz"
	listed := time.Date(2026, 12, 8, 12, 0, 0, 500e6, time.UTC)
	for _, tc := range []struct {
		name     string
		size     int64
		modified time.Time
		refused  string // what the refusal says; "" when the HEAD's ETag is recorded
	}{
		{"the manifest listed", 10, listed.Truncate(time.Second), ""},
		{"a second later", 10, listed.Add(time.Second), ""},
		{"another size", 11, listed, "found 11 bytes, not the 10 listed"},
		{"modified since", 10, listed.Add(2 * time.Second), "last modified at"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := &expiredListing{objects: map[string]manifest.ObjectStamp{k: {Key: k, Size: 10}},
				modified: map[string]time.Time{k: listed}, sinceListing: true}
			requireHeadSinceListing(t, l, id, k, tc.size, tc.modified, tc.refused)
		})
	}
	assert.True(t, newChainListing().sinceListing, "the chain check's listing refuses a HEAD of a rewrite")
}

// TestListExpired_RefusesAHEADOfAManifestRewrittenSinceIt pins the expiry's
// form of #2083's merge review, L1. An expiry's listing (listExpired)
// records when each final manifest of the chain was last modified, and a
// HEAD after it (headStamped, headRecorded) that shows one rewritten since,
// by size or by that time, is refused, as on the chain check's listing: the
// ETag of that HEAD judged the compaction and was recorded by the refresh,
// with the listing's size.
func TestListExpired_RefusesAHEADOfAManifestRewrittenSinceIt(t *testing.T) {
	const id, k = "v", "p/uploads/v/manifest.json.gz"
	at := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	store := listed2083{{Key: aws.String(k), Size: aws.Int64(10), LastModified: aws.Time(at)}}
	for _, tc := range []struct {
		name     string
		size     int64
		modified time.Time
		refused  string // what the refusal says; "" when the HEAD's ETag is recorded
	}{
		{"the manifest listed", 10, at, ""},
		{"another size", 11, at, "found 11 bytes, not the 10 listed"},
		{"modified since", 10, at.Add(2 * time.Second), "last modified at"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, err := listExpired(context.Background(), store, "b", "p", &manifest.Manifest{UploadID: id}, []string{id})
			require.NoError(t, err)
			require.Equal(t, []string{k}, l.finals[id])
			assert.Equal(t, at, l.modified[k], "the listing records when the manifest was last modified")
			requireHeadSinceListing(t, l, id, k, tc.size, tc.modified, tc.refused)
		})
	}
}
