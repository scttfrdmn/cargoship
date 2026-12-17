package manifest

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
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
//
// Review 5: the check it names comes first by S3's dates, a head-object of
// one of upload v2's own data objects, which needs no CloudTrail; then the
// alias's history, re-pointed by UpdateAlias or by DeleteAlias and
// CreateAlias, which CloudTrail's Event history keeps for 90 days; each in
// the bucket's region. It asks whether K is a key the alias named while the
// dataset was written, not when v2 was, as the alias may have moved between
// them; and a full version doesn't spare a restore of an older version the
// flag. The alias recorded as an alias ARN is refused the same way (P5), and
// so is the read --trust-plaintext-manifest alone is given (P2). Review 6:
// the head-object shows the key the object is stored under, which is the
// key the alias named only for an object v2's upload stored, so it names the
// date its LastModified must be no later than, v2's manifest's, which bounds
// v1's objects too, and says what a later one, or one stored again under the
// key refused, shows; and how to tell an object a release before v0.43.0
// stored under the bucket's default key. Review 7: one the user copied in
// place, as the recovery guide's #946 and #1000 steps do, is no sign of
// tampering, and get-bucket-encryption shows only today's default.
func TestManifestStorageGuard_APre044VersionThatRecordsAnAliasIsRefusedUntilTheKeyBelowIsTrusted(t *testing.T) {
	for _, alias := range []string{"alias/mine", "arn:aws:kms:us-west-2:111122223333:alias/mine"} {
		t.Run(alias, func(t *testing.T) { checkRecordedAlias(t, alias) })
	}
}

// checkRecordedAlias is the test above for a version that recorded alias.
func checkRecordedAlias(t *testing.T, alias string) {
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
						"is it a key " + alias + " named while this dataset was written?",
						"aws s3api head-object --bucket b --key ", "SSEKMSKeyId",
						// Review 6: the key the object is stored under, which
						// its date, bounded by v2's manifest's, ties to v2.
						"shows, as SSEKMSKeyId, the key the object is stored under, which is the key the alias named " +
							"then only if upload v2 stored it",
						"its LastModified, which can't be set back, says whether it did: it must be no later than " +
							pre44.UTC().Format(time.RFC3339) + ", when upload v2's manifest was stored",
						"A later LastModified means the object was stored again since, and shows nothing",
						"one stored again under " + tc.key + ", the key this refusal names, is a sign of tampering, " +
							"not evidence for that key, unless you copied it in place yourself, as the recovery guide's " +
							"steps for data uploaded before v0.43.0 or v0.44.0 (#946, #1000) do",
						"no SSEKMSKeyId, or the bucket's default key (aws s3api get-bucket-encryption --bucket b " +
							"--region REGION shows today's), or a key that was the bucket's default then",
						"use the alias's history",
						"s3://b/p/uploads/v1/", "and the same date bounds them", "aws kms describe-key --key-id " + alias + " --region REGION",
						"UpdateAlias, DeleteAlias and CreateAlias", "Event history keeps 90 days", "CloudTrail Lake",
						"--trust-manifest-key " + tc.key, "sync --force --kms-key-id " + tc.key + " --encrypt-manifest",
						"a restore that selects upload v2, or a version that builds on it, still reads both",
						"If " + tc.key + " is no key " + alias + " named while the dataset was written, someone else " +
							"stored upload v1 again"} {
						assert.Contains(t, msg, s, r.what)
					}
					// The head-object names one of v2's own data objects when
					// the chain read shows one, and where they are otherwise.
					if r.meta && r.what == "dataset list" {
						assert.Contains(t, msg, "for KEY one of upload v2's own data objects, under s3://b/p/uploads/v2/", r.what)
					} else {
						assert.Contains(t, msg, "--key "+chunkOf("v2")+" --region REGION", r.what)
					}
					assert.Less(t, strings.Index(msg, "head-object"), strings.Index(msg, "describe-key"),
						r.what+": S3's dates are the first check")
					assert.NotContains(t, msg, "no read needs the flag", r.what)
					assert.NotContains(t, msg, "the key the alias named when that object was stored", r.what+
						": only an object v2 stored shows that, and only its date says so (review 6)")
					assert.NotContains(t, msg, "when upload v2 was written", r.what+": the alias may have moved since v1")
					// #2515: below an encrypted HEAD, a read's walk of v3 goes on
					// past v2's data under v3's key, down to v1, sealed under
					// OTHER, a change of key it refuses beside the alias's
					// refusal of v1, which offers none.
					var ofAlias []string
					for _, l := range strings.Split(msg, "\n") {
						if strings.Contains(l, "upload v1's encrypted manifest") {
							ofAlias = append(ofAlias, l)
						}
					}
					require.NotEmpty(t, ofAlias, r.what)
					assert.NotContains(t, strings.Join(ofAlias, "\n"), "a change of key",
						r.what+": an alias is no second key to trust")
					if tc.chain[0].id == "v3" && !tc.genuine && !r.meta {
						assert.Contains(t, msg, "upload v3's encrypted manifest", r.what)
						assert.Contains(t, msg, "but upload v1, below the version it builds on, v2, is sealed under "+
							other.KMSKeyID, r.what)
					}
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

				// P2: --trust-plaintext-manifest vouches for no key.
				f, c := buildChain(tc.chain)
				g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(c).Trust(true)
				assert.ErrorIs(t, g.CheckHead(context.Background()), ErrManifestKeyNotTrusted, "verify")
				f, c = buildChain(tc.chain)
				g = NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(c).Trust(true).FailReads()
				_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"),
					Key: aws.String(tc.read)})
				require.Error(t, err, "a restore must not read through the chain")
				assert.ErrorIs(t, g.Err(), ErrManifestKeyNotTrusted, "restore")
			})
		}
	}
}

// TestManifestStorageGuard_AWriterJudgesARecordedAliasByItsOwnKey is review
// 5's P4. A writer given its key judges each encrypted version by that key
// (checkSealedKeys), not by keyOver: over a plaintext HEAD written before
// v0.44.0 that records an alias, it builds on the version sealed under its
// key, with the v0.44.0 note, and refuses that version stored again under
// another key. A writer given no key judges the link as a read does, and
// is refused by the encrypted version's own key.
func TestManifestStorageGuard_AWriterJudgesARecordedAliasByItsOwnKey(t *testing.T) {
	const alias = "alias/mine"
	k := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/mine"}
	other := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/other"}
	def := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/bucket-default"}
	now := plaintextOverEncryptedSince.Add(time.Hour)
	pre44 := kmsManifestsSince.Add(-24 * time.Hour)
	v2Data, v1Data := storedObject{k, pre44}, storedObject{k, now}
	v2 := chainVersion{id: "v2", manifest: storedObject{def, pre44}, data: &v2Data, claim: alias}
	genuine := []chainVersion{v2, {id: "v1", encrypted: true, manifest: storedObject{k, now}, data: &v1Data,
		claim: k.KMSKeyID}}
	attack := []chainVersion{v2, {id: "v1", encrypted: true, manifest: storedObject{other, now}, claim: other.KMSKeyID}}
	ctx := context.Background()

	f, c := buildChain(genuine)
	g := NewManifestStorageGuard(f, "b", "p", "v2").Chain(c).WriterKeys([]string{k.KMSKeyID})
	require.NoError(t, g.CheckChain(ctx), "a writer under K builds on the version sealed under K")
	assert.Contains(t, strings.Join(g.Notes(), "\n"), "before v0.44.0")

	f, c = buildChain(attack)
	err := NewManifestStorageGuard(f, "b", "p", "v2").Chain(c).WriterKeys([]string{k.KMSKeyID}).CheckChain(ctx)
	require.ErrorIs(t, err, ErrManifestKeyNotTrusted)
	assert.Contains(t, err.Error(), "is sealed under KMS key "+other.KMSKeyID)
	assert.Contains(t, err.Error(), "isn't sealed under a key this writer knows")

	for _, chain := range [][]chainVersion{genuine, attack} {
		f, c = buildChain(chain)
		err = NewManifestStorageGuard(f, "b", "p", "v2").Chain(c).CheckChain(ctx)
		require.ErrorIs(t, err, ErrManifestKeyNotTrusted, "a writer given no key judges it as a read does")
		assert.Contains(t, err.Error(), "records its data under "+alias)
	}
}
