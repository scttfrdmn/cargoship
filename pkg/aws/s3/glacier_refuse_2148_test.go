package s3

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCheck_RefuseLeavesAnArchivedObjectOut pins #2148: Check asks Refuse of
// each archived object, frozen or in progress, with how its HEAD says it is
// stored. One it refuses is listed in Refused and nowhere else, so it is
// neither priced, requested nor waited for. A readable object isn't asked.
func TestCheck_RefuseLeavesAnArchivedObjectOut(t *testing.T) {
	written := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	const gb = 1 << 30
	kms := func(class s3types.StorageClass, restore *string) *s3.HeadObjectOutput {
		return &s3.HeadObjectOutput{StorageClass: class, ContentLength: aws.Int64(gb), Restore: restore,
			ServerSideEncryption: s3types.ServerSideEncryptionAwsKms, SSEKMSKeyId: aws.String("arn:k"),
			LastModified: aws.Time(written)}
	}
	client := &mockGlacierClient{heads: map[string]*s3.HeadObjectOutput{
		"frozen-refused": kms(s3types.StorageClassGlacier, nil),
		"frozen-kept":    {StorageClass: s3types.StorageClassGlacier, ContentLength: aws.Int64(gb), ServerSideEncryption: s3types.ServerSideEncryptionAes256},
		"pending":        kms(s3types.StorageClassDeepArchive, aws.String(`ongoing-request="true"`)),
		"readable":       kms(s3types.StorageClassStandard, nil),
	}}
	refusal := errors.New("refused by the reader")
	var asked []GlacierObjectInfo
	gr := NewGlacierRestorer(client, 0)
	gr.Refuse = func(_ context.Context, o GlacierObjectInfo) error {
		asked = append(asked, o)
		if o.SSEKMSKeyID != "" {
			return refusal
		}
		return nil
	}
	keys := []string{"frozen-refused", "frozen-kept", "pending", "readable"}
	report, err := gr.Check(context.Background(), "b", keys, RestoreTierStandard)
	require.NoError(t, err)

	require.Len(t, asked, 3, "each archived object is asked, the readable one isn't")
	assert.Equal(t, "frozen-refused", asked[0].Key)
	assert.Equal(t, string(s3types.ServerSideEncryptionAwsKms), asked[0].ServerSideEncryption, "with its HEAD's encryption")
	assert.Equal(t, "arn:k", asked[0].SSEKMSKeyID)
	assert.Equal(t, written, asked[0].LastModified, "and date")

	require.Len(t, report.Refused, 2)
	assert.Equal(t, []string{"frozen-refused", "pending"}, report.RefusedKeys())
	assert.ErrorIs(t, report.Refused[0].Err, refusal)
	assert.Equal(t, "frozen-refused", report.Refused[0].Asked)
	assert.Equal(t, []string{"frozen-kept", "readable"}, report.Keys(), "a refused object isn't checked for the restore")
	assert.Equal(t, []string{"frozen-kept"}, report.Frozen)
	assert.Empty(t, report.InProgress, "nor waited for")
	assert.Equal(t, 1, report.RestoreRequests, "nor priced")
	assert.InDelta(t, 2.0, report.TotalSizeGB, 1e-9)

	want, err := NewGlacierRestorer(client, 0).Check(context.Background(), "b", []string{"frozen-kept", "readable"}, RestoreTierStandard)
	require.NoError(t, err)
	assert.InDelta(t, want.EstimatedCostUSD, report.EstimatedCostUSD, 1e-12, "the estimate is the kept objects'")

	require.NoError(t, gr.RequestRestore(context.Background(), "b", report, RestoreTierStandard))
	assert.Equal(t, map[string]bool{"frozen-kept": true}, client.restored, "only the kept frozen object is requested")
}
