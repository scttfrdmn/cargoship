package manifest

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_APre044VersionThatRecordsAnAliasIsRefusedUntilTheKeyBelowIsTrusted
// pins #2421's review 4. A plaintext version written before v0.44.0 that
// records its data under an alias (--kms-key-id alias/mine), over a version
// whose manifest is encrypted, got a note: the alias names no one key to
// compare with the envelope's, and --trust-manifest-key takes no alias. So
// someone who may write to the bucket, and seal under a key OTHER the reader
// may decrypt with, could store the encrypted version again under OTHER,
// naming no data: every judge passed it with that note, a legitimate dataset
// printing the same note on every read, under an encrypted HEAD too, with
// the plaintext manifest under SSE-S3, and with --trust-manifest-key K; and
// a restore left the replaced version's files out. Such a version is now
// refused by the key the encrypted version is sealed under, an ARN, which
// the user checks against what the alias named and trusts: a genuine dataset
// passes once K is trusted, and the attack stays refused, as OTHER isn't K.
func TestManifestStorageGuard_APre044VersionThatRecordsAnAliasIsRefusedUntilTheKeyBelowIsTrusted(t *testing.T) {
	const alias = "alias/mine"
	k := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/mine"}
	other := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/other"}
	now := plaintextOverEncryptedSince.Add(time.Hour)
	pre44 := kmsManifestsSince.Add(-24 * time.Hour)
	at := func(e ObjectEncryption, when time.Time) storedObject { return storedObject{e, when} }
	data := func(e ObjectEncryption, when time.Time) *storedObject { o := at(e, when); return &o }
	sealed := func(id string, e ObjectEncryption, d *storedObject) chainVersion {
		return chainVersion{id: id, encrypted: true, manifest: at(e, now), data: d, claim: e.KMSKeyID}
	}
	for _, def := range []ObjectEncryption{
		{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/bucket-default"},
		{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/aws-managed-s3"},
		{Algorithm: "AES256"},
	} {
		// v2 as that incremental stored it: its manifest under the bucket's
		// default encryption, its data under the key the alias named, K.
		v2 := chainVersion{id: "v2", manifest: at(def, pre44), data: data(k, pre44), claim: alias}
		v3 := sealed("v3", k, data(k, now))
		for _, tc := range []struct {
			name  string
			chain []chainVersion
			read  string
			// key is the key upload v1 is sealed under: the key to trust.
			key string
			// genuine says the chain is as CargoShip wrote it: trusting K
			// passes it. Otherwise v1 was stored again, under OTHER.
			genuine bool
		}{
			{name: "the dataset's own history, a plaintext HEAD",
				chain: []chainVersion{v2, sealed("v1", k, data(k, now))}, read: chunkOf("v1"), key: k.KMSKeyID,
				genuine: true},
			{name: "the dataset's own history, below an encrypted HEAD",
				chain: []chainVersion{v3, v2, sealed("v1", k, data(k, now))}, read: chunkOf("v1"), key: k.KMSKeyID,
				genuine: true},
			{name: "v1 stored again under another key, naming no data",
				chain: []chainVersion{v2, sealed("v1", other, nil)}, read: chunkOf("v2"), key: other.KMSKeyID},
			{name: "v1 stored again under another key, below an encrypted HEAD",
				chain: []chainVersion{v3, v2, sealed("v1", other, nil)}, read: chunkOf("v2"), key: other.KMSKeyID},
		} {
			t.Run(def.Algorithm+def.KMSKeyID+"/"+tc.name, func(t *testing.T) {
				for _, r := range runPre044Judges(t, tc.chain, tc.read, nil) {
					require.Error(t, r.err, r.what)
					assert.ErrorIs(t, r.err, ErrManifestKeyNotTrusted, r.what)
					msg := r.err.Error()
					for _, s := range []string{"upload v1's encrypted manifest", "is sealed under KMS key " + tc.key,
						"upload v2, which builds on it", "before v0.44.0", "records its data under " + alias,
						"aws kms describe-key --key-id " + alias, "UpdateAlias", "--trust-manifest-key " + tc.key,
						"sync --force --kms-key-id " + tc.key + " --encrypt-manifest",
						"someone else stored upload v1 again"} {
						assert.Contains(t, msg, s, r.what)
					}
					assert.NotContains(t, msg, "a change of key", r.what+": an alias is no second key to trust")
					if def.KMSKeyID != "" {
						assert.NotContains(t, msg, def.KMSKeyID, r.what+": the bucket's default key is no key of the dataset")
					}
				}

				// The user who habitually trusts the dataset's key K: a
				// genuine chain passes, noted; v1 stored again under OTHER
				// is still refused.
				for _, r := range runPre044Judges(t, tc.chain, tc.read, []string{k.KMSKeyID}) {
					if !tc.genuine {
						require.Error(t, r.err, r.what+": OTHER isn't trusted")
						assert.ErrorIs(t, r.err, ErrManifestKeyNotTrusted, r.what)
						assert.Contains(t, r.err.Error(), "is sealed under KMS key "+other.KMSKeyID, r.what)
						continue
					}
					require.NoError(t, r.err, r.what)
					joined := strings.Join(r.notes, "\n")
					assert.Contains(t, joined, "trusted on request (--trust-manifest-key "+k.KMSKeyID+"): upload v1's", r.what)
					assert.Contains(t, joined, "records its data under "+alias, r.what)
				}
			})
		}
	}
}
