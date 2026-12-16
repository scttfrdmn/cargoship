package encryption

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResolveKey pins ResolveKey as the #2363 review's writers use it: a key
// ARN or key ID names its key for no request, and an alias names the key KMS
// reports for a data key generated under it, the key it points at now.
func TestResolveKey(t *testing.T) {
	const arn = "arn:aws:kms:us-west-2:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab"
	ctx := context.Background()
	id := ManifestIdentity{UploadID: "u1"}
	for _, tc := range []struct {
		name     string
		key      string
		reported *string // the KeyId GenerateDataKey reports; nil: the one asked for
		genErr   error
		want     string
		wantErr  string
		wantGens int
	}{
		{name: "a key ARN", key: arn, want: arn},
		{name: "a key ID", key: "1234abcd-12ab-34cd-56ef-1234567890ab", want: "1234abcd-12ab-34cd-56ef-1234567890ab"},
		{name: "an alias", key: "alias/backups", reported: aws.String(arn), want: arn, wantGens: 1},
		{name: "an alias KMS reports no key for", key: "alias/backups", reported: aws.String(""),
			wantErr: "didn't report which key", wantGens: 1},
		{name: "an alias KMS refuses", key: "alias/backups", genErr: errors.New("AccessDeniedException"),
			wantErr: "AccessDeniedException", wantGens: 1},
		{name: "no key", key: "", wantErr: "a KMS client and key are required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gens := 0
			c := &MockKMSClient{generateDataKeyFunc: func(_ context.Context, in *kms.GenerateDataKeyInput,
				_ ...func(*kms.Options)) (*kms.GenerateDataKeyOutput, error) {
				gens++
				assert.Equal(t, id.encryptionContext(), in.EncryptionContext)
				if tc.genErr != nil {
					return nil, tc.genErr
				}
				keyID := in.KeyId
				if tc.reported != nil {
					keyID = tc.reported
				}
				return &kms.GenerateDataKeyOutput{Plaintext: make([]byte, 32), KeyId: keyID}, nil
			}}
			got, err := ResolveKey(ctx, c, tc.key, id)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.want, got)
			}
			assert.Equal(t, tc.wantGens, gens)
		})
	}
	t.Run("no client", func(t *testing.T) {
		_, err := ResolveKey(ctx, nil, "alias/backups", id)
		require.Error(t, err)
	})
}
