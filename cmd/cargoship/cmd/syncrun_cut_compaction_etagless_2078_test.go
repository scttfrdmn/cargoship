package cmd

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// fixedHead2083 is a store whose HEADs answer with out.
type fixedHead2083 struct{ out *s3.HeadObjectOutput }

func (f fixedHead2083) HeadObject(context.Context, *s3.HeadObjectInput, ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	return f.out, nil
}

// TestExpiredListing_HeadSinceListing pins #2083's merge review, L1, on the
// chain check's listing (newChainListing): a HEAD of a manifest it listed
// with no ETag that shows the manifest rewritten since, by another size, or
// by a time last modified more than a second after the one listed, is
// refused, and its ETag isn't the manifest's. One that doesn't is the ETag
// recorded. An expiry's listing (listExpired) records a HEAD's ETag as
// before: it compares the HEAD with a stamp or record it already has.
func TestExpiredListing_HeadSinceListing(t *testing.T) {
	const id, k = "v", "p/uploads/v/manifest.json.gz"
	listed := time.Date(2026, 12, 8, 12, 0, 0, 500e6, time.UTC)
	for _, tc := range []struct {
		name     string
		since    bool // the chain check's listing
		size     int64
		modified time.Time
		refused  string // what the refusal says; "" when the HEAD's ETag is recorded
	}{
		{"the chain check's listing, the manifest listed", true, 10, listed.Truncate(time.Second), ""},
		{"the chain check's listing, a second later", true, 10, listed.Add(time.Second), ""},
		{"the chain check's listing, another size", true, 11, listed, "found 11 bytes, not the 10 listed"},
		{"the chain check's listing, modified since", true, 10, listed.Add(2 * time.Second), "last modified at"},
		{"an expiry's listing, another size", false, 11, listed, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := &expiredListing{objects: map[string]manifest.ObjectStamp{k: {Key: k, Size: 10}},
				modified: map[string]time.Time{k: listed}, sinceListing: tc.since}
			head := fixedHead2083{&s3.HeadObjectOutput{ETag: aws.String(`"h"`), ContentLength: aws.Int64(tc.size),
				LastModified: aws.Time(tc.modified)}}
			err := l.head(context.Background(), head, "b", id, k)
			if tc.refused == "" {
				require.NoError(t, err)
				assert.Equal(t, `"h"`, l.etag(k))
				return
			}
			var changed *parentChangedError
			require.ErrorAs(t, err, &changed)
			assert.Equal(t, id, changed.uploadID)
			assert.Contains(t, err.Error(), "(upload "+id+") was rewritten")
			assert.Contains(t, err.Error(), tc.refused)
			assert.Empty(t, l.etag(k), "the HEAD's ETag isn't the manifest listed")
		})
	}
	assert.True(t, newChainListing().sinceListing, "the chain check's listing refuses a HEAD of a rewrite")
}
