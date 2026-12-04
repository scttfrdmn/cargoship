package s3

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tieringClient is a fake HeadObject/RestoreObject for INTELLIGENT_TIERING
// objects, which the emulator can't model: it answers HeadObject from heads
// and records every RestoreObject request.
type tieringClient struct {
	mu       sync.Mutex
	heads    map[string]*s3.HeadObjectOutput
	requests []*s3.RestoreObjectInput
}

func (c *tieringClient) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := *c.heads[*in.Key]
	return &cp, nil
}

func (c *tieringClient) RestoreObject(_ context.Context, in *s3.RestoreObjectInput, _ ...func(*s3.Options)) (*s3.RestoreObjectOutput, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests = append(c.requests, in)
	return &s3.RestoreObjectOutput{}, nil
}

// itHead is the HeadObject answer for an INTELLIGENT_TIERING object in tier
// (ARCHIVE_ACCESS, DEEP_ARCHIVE_ACCESS, or "" for a tier read without a
// restore), with restore as its x-amz-restore header ("" for none).
func itHead(tier s3types.ArchiveStatus, restore string) *s3.HeadObjectOutput {
	out := &s3.HeadObjectOutput{StorageClass: s3types.StorageClassIntelligentTiering,
		ArchiveStatus: tier, ContentLength: aws.Int64(1 << 20)}
	if restore != "" {
		out.Restore = aws.String(restore)
	}
	return out
}

// TestGlacierRestorer_IntelligentTieringArchiveTiers pins #1434's tiering
// half: isGlacierClass saw only GLACIER and DEEP_ARCHIVE, so a chunk that
// INTELLIGENT_TIERING had moved to its Archive Access or Deep Archive Access
// tier was reported accessible, no retrieval was requested, and the download
// failed with InvalidObjectState. Such a chunk is now frozen until it is
// restored, and its restore request carries no Days: S3 rejects Days for an
// INTELLIGENT_TIERING object, whose restored copy moves back to the Frequent
// Access tier rather than expiring.
func TestGlacierRestorer_IntelligentTieringArchiveTiers(t *testing.T) {
	tests := []struct {
		name string
		head *s3.HeadObjectOutput
		want GlacierObjectRestoreStatus
	}{
		{"frequent access tier", itHead("", ""), GlacierObjectAccessible},
		{"archive access, not restored", itHead(s3types.ArchiveStatusArchiveAccess, ""), GlacierObjectFrozen},
		{"deep archive access, not restored", itHead(s3types.ArchiveStatusDeepArchiveAccess, ""), GlacierObjectFrozen},
		{"archive access, restoring", itHead(s3types.ArchiveStatusArchiveAccess, `ongoing-request="true"`), GlacierObjectRestoreInProgress},
		{"restored", itHead("", `ongoing-request="false"`), GlacierObjectAccessible},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &tieringClient{heads: map[string]*s3.HeadObjectOutput{"k": tt.head}}
			report, err := NewGlacierRestorer(c, 7).Check(context.Background(), "b", []string{"k"}, RestoreTierStandard)
			require.NoError(t, err)
			require.Len(t, report.Objects, 1)
			assert.Equal(t, tt.want, report.Objects[0].Status)
		})
	}

	t.Run("restore request has no Days", func(t *testing.T) {
		c := &tieringClient{heads: map[string]*s3.HeadObjectOutput{
			"it": itHead(s3types.ArchiveStatusDeepArchiveAccess, ""),
			"gl": {StorageClass: s3types.StorageClassGlacier, ContentLength: aws.Int64(1 << 20)},
		}}
		gr := NewGlacierRestorer(c, 7)
		report, err := gr.CheckAndRestore(context.Background(), "b", []string{"it", "gl"}, RestoreTierBulk)
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"it", "gl"}, report.JustRequested)
		require.Len(t, c.requests, 2)
		for _, in := range c.requests {
			switch *in.Key {
			case "it":
				assert.Nil(t, in.RestoreRequest.Days, "S3 rejects Days for INTELLIGENT_TIERING")
			case "gl":
				assert.Equal(t, int32(7), aws.ToInt32(in.RestoreRequest.Days))
			}
			require.NotNil(t, in.RestoreRequest.GlacierJobParameters)
			assert.Equal(t, s3types.TierBulk, in.RestoreRequest.GlacierJobParameters.Tier)
		}
	})

	t.Run("no expedited from deep archive access", func(t *testing.T) {
		c := &tieringClient{heads: map[string]*s3.HeadObjectOutput{"it": itHead(s3types.ArchiveStatusDeepArchiveAccess, "")}}
		gr := NewGlacierRestorer(c, 7)
		report, err := gr.Check(context.Background(), "b", []string{"it"}, RestoreTierExpedited)
		require.NoError(t, err)
		err = gr.RequestRestore(context.Background(), "b", report, RestoreTierExpedited)
		require.ErrorIs(t, err, ErrTierUnsupported)
		assert.Empty(t, c.requests)
		assert.True(t, strings.Contains(err.Error(), "Deep Archive Access"), err.Error())
	})
}
