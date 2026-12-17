package s3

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

// TestCheck_RefuseLeavesOutAnObjectWhoseReadIsBilled pins #2458: Check asked
// Refuse only of archived objects (#2148), so a GLACIER_IR, STANDARD_IA or
// ONEZONE_IA object, readable at once but billed for each GB read, was
// priced, counted against the cap and read, and refused only then. Check
// asks Refuse of each of them now, and leaves out of the report and the
// estimate each one it refuses. An object whose read S3 doesn't bill, in
// STANDARD, INTELLIGENT_TIERING or a restored copy, isn't asked.
func TestCheck_RefuseLeavesOutAnObjectWhoseReadIsBilled(t *testing.T) {
	const gb = 1 << 30
	head := func(class s3types.StorageClass, kms bool, restore *string) *s3.HeadObjectOutput {
		out := &s3.HeadObjectOutput{StorageClass: class, ContentLength: aws.Int64(gb), Restore: restore,
			ServerSideEncryption: s3types.ServerSideEncryptionAes256}
		if kms {
			out.ServerSideEncryption, out.SSEKMSKeyId = s3types.ServerSideEncryptionAwsKms, aws.String("arn:k")
		}
		return out
	}
	client := &mockGlacierClient{heads: map[string]*s3.HeadObjectOutput{
		"ir-refused":      head(s3types.StorageClassGlacierIr, true, nil),
		"ia-refused":      head(s3types.StorageClassStandardIa, true, nil),
		"onezone-refused": head(s3types.StorageClassOnezoneIa, true, nil),
		"ir-kept":         head(s3types.StorageClassGlacierIr, false, nil),
		"standard":        head(s3types.StorageClassStandard, true, nil),
		"tiering":         head(s3types.StorageClassIntelligentTiering, true, nil),
		"restored":        head(s3types.StorageClassGlacier, true, aws.String(`ongoing-request="false"`)),
	}}
	refusal := errors.New("refused by the reader")
	var asked []string
	gr := NewGlacierRestorer(client, 0)
	gr.Refuse = func(_ context.Context, o GlacierObjectInfo) error {
		asked = append(asked, o.Key)
		if o.SSEKMSKeyID != "" {
			return refusal
		}
		return nil
	}
	keys := []string{"ir-refused", "ia-refused", "onezone-refused", "ir-kept", "standard", "tiering", "restored"}
	report, err := gr.Check(context.Background(), "b", keys, RestoreTierStandard)
	require.NoError(t, err)

	assert.Equal(t, []string{"ir-refused", "ia-refused", "onezone-refused", "ir-kept"}, asked,
		"each object whose read is billed is asked, and no other")
	require.Equal(t, []string{"ir-refused", "ia-refused", "onezone-refused"}, report.RefusedKeys())
	assert.ErrorIs(t, report.Refused[0].Err, refusal)
	kept := []string{"ir-kept", "standard", "tiering", "restored"}
	assert.Equal(t, kept, report.Keys(), "a refused object isn't the restore's")
	assert.Equal(t, kept, report.Accessible)
	assert.Equal(t, []string{"GLACIER_IR"}, report.RetrievalClasses, "nor priced: no IA class is")
	assert.InDelta(t, 4.0, report.TotalSizeGB, 1e-9)

	want, err := NewGlacierRestorer(client, 0).Check(context.Background(), "b", kept, RestoreTierStandard)
	require.NoError(t, err)
	assert.Positive(t, want.EstimatedCostUSD, "the kept GLACIER_IR object's read is billed")
	assert.InDelta(t, want.EstimatedCostUSD, report.EstimatedCostUSD, 1e-12, "the estimate is the kept objects'")
}
