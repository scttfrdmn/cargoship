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
// genuine one is dated by it. #2562: verify and a read HEAD that object, and
// now judge its date themselves: dated after v2's manifest, under a key that
// manifest neither records nor is stored under, it was stored over. The
// metadata readers, which HEAD no data, still refuse v1's key and name the
// date.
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
				if tc.storedAgain && !r.meta {
					// #2562: the checks that HEAD the data date it, and an
					// object under another key than its manifest records or
					// is stored under, dated after that manifest, was stored
					// over: it shows nothing, and they say so themselves.
					require.ErrorIs(t, r.err, ErrManifestDowngrade, r.what)
					assert.NotErrorIs(t, r.err, ErrManifestKeyNotTrusted, r.what)
					assert.Contains(t, r.err.Error(), ErrDataStoredOver.Error(), r.what)
					assert.Contains(t, r.err.Error(), "data object s3://b/"+chunkOf("v2")+" is stored with SSE-KMS under "+
						other.KMSKeyID+", and S3 dates it after its manifest", r.what)
					continue
				}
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

// TestManifestStorageGuard_TheAliasRefusalNamesAnObjectTheVersionStored is
// #2421's review 6, nit 4. For the HEAD, a version's own data objects
// include those at the prefix root it names (#591), which an older version,
// a v0.30.0 direct upload, may have stored; the refusal named the first,
// as one of upload v2's own. It now names one under v2's own root when v2
// names one, and says what an object at the prefix root is when that is all
// v2 names: an object an older version stored is still the dataset's, and
// dated by the same bound.
func TestManifestStorageGuard_TheAliasRefusalNamesAnObjectTheVersionStored(t *testing.T) {
	const alias = "alias/mine"
	k := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/mine"}
	now := plaintextOverEncryptedSince.Add(time.Hour)
	pre44 := kmsManifestsSince.Add(-24 * time.Hour)
	old := pre44.Add(-365 * 24 * time.Hour)
	const atRoot = "p/shard-0/chunk-0.tar.zst"
	ctx := context.Background()

	for _, tc := range []struct {
		name      string
		named     []string
		want      string
		inherited bool
	}{
		{name: "its own, after one at the prefix root", named: []string{atRoot, chunkOf("v2")}, want: chunkOf("v2")},
		{name: "only one at the prefix root", named: []string{atRoot}, want: atRoot, inherited: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &storageFakeS3{objects: map[string]storedObject{
				atRoot:                                   {k, old},
				chunkOf("v1"):                            {k, now},
				UploadKey("p", "v2", ManifestFileNameGZ): {ObjectEncryption{Algorithm: "AES256"}, pre44},
				UploadKey("p", "v1", EncryptedManifestFileNameGZ): {k, now},
			}}
			v2 := &Manifest{UploadID: "v2", Prefix: "p", PreviousManifestID: "v1",
				Encryption: &EncryptionMetadata{DataKMSKeyID: alias}}
			for _, key := range tc.named {
				v2.Chunks = append(v2.Chunks, ChunkEntry{S3Key: key})
				if _, ok := f.objects[key]; !ok {
					f.objects[key] = storedObject{k, pre44}
				}
			}
			v1 := &Manifest{UploadID: "v1", Prefix: "p", Encryption: &EncryptionMetadata{DataKMSKeyID: k.KMSKeyID},
				Chunks: []ChunkEntry{{S3Key: atRoot}, {S3Key: chunkOf("v1")}}}
			srcs := map[string]ManifestSource{
				"v2": {Bucket: "b", Key: UploadKey("p", "v2", ManifestFileNameGZ)},
				"v1": {Bucket: "b", Key: UploadKey("p", "v1", EncryptedManifestFileNameGZ), Encrypted: true,
					KeyID: k.KMSKeyID},
			}
			c := NewReadChain("p", []*Manifest{v2, v1}, srcs)
			err := NewManifestStorageGuard(f, "b", "p", "v2").Chain(c).CheckHead(ctx)
			require.ErrorIs(t, err, ErrManifestKeyNotTrusted)
			msg := err.Error()
			require.Contains(t, msg, "records its data under "+alias, "the test tests nothing otherwise")
			assert.Contains(t, msg, "--key "+tc.want+" --region REGION")
			if tc.inherited {
				assert.Contains(t, msg, "on an object at the dataset's prefix root that upload v2 names, which it or "+
					"an older version stored")
				assert.Contains(t, msg, "only if an upload of this dataset that passed the alias stored it")
				assert.NotContains(t, msg, "on one of upload v2's own data objects")
				return
			}
			assert.Contains(t, msg, "on one of upload v2's own data objects")
			assert.Contains(t, msg, "only if upload v2 stored it")
		})
	}
}
