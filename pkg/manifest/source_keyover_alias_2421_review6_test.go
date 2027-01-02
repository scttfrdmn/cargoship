package manifest

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_AnAliasVersionsObjectStoredAgainShowsNothing pins
// #2421's review 6. The refusal of an encrypted version below a plaintext
// one written before v0.44.0 that records an alias sends the user first to a
// head-object of one of that plaintext version's own data objects, which it
// names, and said its SSEKMSKeyId was "the key the alias named when that
// object was stored". It is the key whoever stored the object last chose:
// someone who stores v1 again under OTHER, naming no data, can store v2's
// object again under OTHER too, with s3:PutObject alone, and the check then
// showed the key the refusal names, which the user trusted, and v1's files
// dropped out of every read. The refusal now names the date the object's
// LastModified, which S3 can't set back, must be no later than: when v2's
// manifest was stored. Both objects show the key the refusal names; only the
// genuine one is dated by it.
func TestManifestStorageGuard_AnAliasVersionsObjectStoredAgainShowsNothing(t *testing.T) {
	const alias = "alias/mine"
	k := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/mine"}
	other := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/other"}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	now := plaintextOverEncryptedSince.Add(time.Hour)
	pre44 := kmsManifestsSince.Add(-24 * time.Hour)
	bound := "no later than " + pre44.UTC().Format(time.RFC3339) + ", when upload v2's manifest was stored"
	ctx := context.Background()

	for _, tc := range []struct {
		name string
		// v2Data is how v2's own object is stored, v1 what v1 is sealed under.
		v2Data storedObject
		v1     ObjectEncryption
		v1Data *storedObject
		// storedAgain says v2's object was stored again since its manifest.
		storedAgain bool
	}{
		{name: "the dataset's own history", v2Data: storedObject{k, pre44}, v1: k, v1Data: &storedObject{k, now}},
		{name: "v1 and v2's object stored again under OTHER", v2Data: storedObject{other, now}, v1: other,
			storedAgain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain := []chainVersion{
				{id: "v2", manifest: storedObject{sses3, pre44}, data: &tc.v2Data, claim: alias},
				{id: "v1", encrypted: true, manifest: storedObject{tc.v1, now}, data: tc.v1Data, claim: tc.v1.KMSKeyID},
			}
			for _, r := range runPre044Judges(t, chain, chunkOf("v2"), nil) {
				require.ErrorIs(t, r.err, ErrManifestKeyNotTrusted, r.what)
				msg := r.err.Error()
				assert.Contains(t, msg, "is sealed under KMS key "+tc.v1.KMSKeyID, r.what)
				assert.Contains(t, msg, bound, r.what)
				assert.Contains(t, msg, "A later LastModified means the object was stored again since, and shows "+
					"nothing", r.what)
				assert.Contains(t, msg, ", the key this refusal names, is a sign of tampering", r.what)
				if !r.meta || r.what != "dataset list" {
					assert.Contains(t, msg, "--key "+chunkOf("v2")+" --region REGION", r.what)
				}
			}

			// What the check the refusal names shows: the key it names,
			// either way, and only the object's date tells them apart.
			f, _ := buildChain(chain)
			head, err := f.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("b"), Key: aws.String(chunkOf("v2"))})
			require.NoError(t, err)
			assert.Equal(t, tc.v1.KMSKeyID, aws.ToString(head.SSEKMSKeyId), "the object shows the key refused")
			assert.Equal(t, tc.storedAgain, aws.ToTime(head.LastModified).After(pre44),
				"an object stored again is dated after the bound the refusal names")
		})
	}
}
