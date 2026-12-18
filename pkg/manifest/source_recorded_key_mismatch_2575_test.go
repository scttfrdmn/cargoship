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

// recordedMismatch2575 is the phrase a refusal of #2575 says a version's
// data and its manifest disagree on its key with.
const recordedMismatch2575 = "while its manifest records its data under "

// overwritten2575 is plaintext version id whose manifest records its data
// under recorded, after an overwrite (#2575, probe E2 of #2573's review):
// its data object stored again under k, and then its manifest, as it was,
// stored again under k too, so the version's own check, which judges its
// manifest by how its data is stored, passes it.
func overwritten2575(id string, recorded, k ObjectEncryption) chainVersion {
	return chainVersion{id: id, manifest: storedObject{k, sealedNow.Add(2 * time.Hour)},
		data: &storedObject{k, sealedNow.Add(time.Hour)}, claim: recorded.KMSKeyID}
}

// assertRecordedMismatch2575 checks that err refuses upload sealed for the
// data of upload below, stored under found while its manifest records
// recorded: a change of key, which needs both keys trusted.
func assertRecordedMismatch2575(t *testing.T, err error, sealed, below, found, recorded string) {
	t.Helper()
	require.Error(t, err, "upload %s's data is under %s, and its manifest records %s", below, found, recorded)
	assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
	msg := err.Error()
	assert.Contains(t, msg, "upload "+sealed+"'s encrypted manifest")
	assert.Contains(t, msg, "the data of upload "+below)
	assert.Contains(t, msg, "is stored with SSE-KMS under "+found)
	assert.Contains(t, msg, recordedMismatch2575+recorded)
	assert.Contains(t, msg, "a change of key is trusted only when both keys are")
}

// TestManifestStorageGuard_ADataKeyThatIsntTheKeyItsManifestRecordsIsAKeyChange
// pins #2575 for reads. Below a version sealed over plaintext ones, the walk
// judged each version by the key its data is stored under, and never by the
// key its manifest records. So someone who may store objects stored junk
// over a version's sampled object under their key Ka, left its manifest
// recording the dataset's Kds, and planted a version sealed under Ka over it:
// its data under Ka matched the seal key, and its own files read with no flag
// (probe E2). The data's key and the recorded key disagree, which is the
// evidence: the version is judged as a change of key from the key it records
// to the key its data is under, which needs both keys trusted, as a change of
// key below a sealed version does (#2515).
func TestManifestStorageGuard_ADataKeyThatIsntTheKeyItsManifestRecordsIsAKeyChange(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	sealed := func(id string, k ObjectEncryption) chainVersion {
		return chainVersion{id: id, encrypted: true, manifest: sealedAt(k), data: sealedData(k)}
	}
	plain := func(id string, k ObjectEncryption) chainVersion {
		return chainVersion{id: id, manifest: sealedAt(k), data: sealedData(k), claim: k.KMSKeyID}
	}
	for _, tc := range []struct {
		name  string
		chain []chainVersion
		read  string
		below string // the version whose data and manifest disagree
	}{
		{name: "E2: straight over v1, the sealed version's own data",
			chain: []chainVersion{sealed("v3", ka), overwritten2575("v1", kds, ka)}, read: chunkOf("v3"), below: "v1"},
		{name: "E2: straight over v1, v1's data",
			chain: []chainVersion{sealed("v3", ka), overwritten2575("v1", kds, ka)}, read: chunkOf("v1"), below: "v1"},
		{name: "E2: over a deletion-only plant",
			chain: []chainVersion{sealed("v3", ka), deletionOnly2515("d", ka), overwritten2575("v1", kds, ka)},
			read:  chunkOf("v3"), below: "v1"},
		{name: "E2: below a version whose data is under the seal key",
			chain: []chainVersion{sealed("v4", ka), plain("v3", ka), overwritten2575("v2", kds, ka)}, read: chunkOf("v4"),
			below: "v2"},
		{name: "E2: two versions overwritten",
			chain: []chainVersion{sealed("v4", ka), overwritten2575("v2", kds, ka), overwritten2575("v1", kds, ka)},
			read:  chunkOf("v4"), below: "v2"},
		{name: "E2: above an encrypted version under the dataset's key",
			chain: []chainVersion{sealed("v3", ka), overwritten2575("v2", kds, ka), sealed("v1", ka)}, read: chunkOf("v3"),
			below: "v2"},
	} {
		for _, trust := range []struct {
			name  string
			keys  []string
			plain bool
		}{
			{name: "nothing trusted"},
			{name: "the seal key trusted", keys: []string{ka.KMSKeyID}},
			{name: "the recorded key trusted", keys: []string{kds.KMSKeyID}},
			{name: "plaintext manifests and the seal key trusted", keys: []string{ka.KMSKeyID}, plain: true},
		} {
			t.Run(tc.name+", "+trust.name, func(t *testing.T) {
				f, c := buildChain(tc.chain)
				g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(c).TrustKeys(trust.keys).Trust(trust.plain).
					FailReads()
				_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(tc.read)})
				assertRecordedMismatch2575(t, err, tc.chain[0].id, tc.below, ka.KMSKeyID, kds.KMSKeyID)
				assert.Contains(t, err.Error(), chunkOf(tc.below), "the object whose key disagrees is named")
			})
		}
		t.Run(tc.name+", both keys trusted", func(t *testing.T) {
			f, c := buildChain(tc.chain)
			g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(c).TrustKeys([]string{ka.KMSKeyID, kds.KMSKeyID}).
				FailReads()
			_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(tc.read)})
			require.NoError(t, err, "a change of key between two keys trusted")
			require.NoError(t, g.Err())
			assert.True(t, strings.Contains(strings.Join(g.Notes(), "\n"), recordedMismatch2575+kds.KMSKeyID),
				"trusted on request, with a note: %v", g.Notes())
		})
	}
	t.Run("data under a third key, the seal key and it trusted", func(t *testing.T) {
		// The change of key from the data's key to the seal key is trusted;
		// the key the manifest records is a third, judged too.
		k3 := sealedK3
		chain := []chainVersion{sealed("v3", ka), overwritten2575("v1", kds, k3)}
		f, c := buildChain(chain)
		g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).TrustKeys([]string{ka.KMSKeyID, k3.KMSKeyID}).FailReads()
		_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(chunkOf("v3"))})
		assertRecordedMismatch2575(t, err, "v3", "v1", k3.KMSKeyID, kds.KMSKeyID)
		// PR #2582 review round 2, n3: the move named is between two keys,
		// and the third is said apart.
		assert.Contains(t, err.Error(), "(a move from "+kds.KMSKeyID+" to "+ka.KMSKeyID+", from the key upload v1's "+
			"manifest records to the key this version is sealed under. Its data is under a third key, "+k3.KMSKeyID+
			", judged on its own")

		f, c = buildChain(chain)
		g = NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).
			TrustKeys([]string{ka.KMSKeyID, k3.KMSKeyID, kds.KMSKeyID}).FailReads()
		_, err = g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(chunkOf("v3"))})
		require.NoError(t, err, "each key trusted")
	})
	t.Run("plain verify", func(t *testing.T) {
		f, c := buildChain([]chainVersion{sealed("v3", ka), overwritten2575("v1", kds, ka)})
		g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c)
		assertRecordedMismatch2575(t, g.CheckHead(context.Background()), "v3", "v1", ka.KMSKeyID, kds.KMSKeyID)
	})
}

// TestManifestStorageGuard_ADataKeyItsManifestRecordsReadsAsBefore is the
// other side of #2575: what doesn't disagree, or can't be compared, reads as
// before. A manifest that records no key, or records an alias, which names no
// one key; one that records the key by its key ID; data stored, with its
// version's manifest, before v0.44.0, when CargoShip stored a --kms-key-id
// upload's data under the bucket's default key; and a genuine rotation, each
// version's data under the key its manifest records, which is refused as the
// change of key it is (#2515), and no more.
func TestManifestStorageGuard_ADataKeyItsManifestRecordsReadsAsBefore(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	sealed := func(id string, k ObjectEncryption) chainVersion {
		return chainVersion{id: id, encrypted: true, manifest: sealedAt(k), data: sealedData(k)}
	}
	records := func(claim string) chainVersion {
		v := overwritten2575("v1", kds, ka)
		v.claim = claim
		return v
	}
	old := kmsManifestsSince.Add(-48 * time.Hour)
	oldData := chainVersion{id: "v1", manifest: storedObject{ka, old}, data: &storedObject{ka, old.Add(-time.Hour)},
		claim: kds.KMSKeyID}
	for _, tc := range []struct {
		name  string
		chain []chainVersion
	}{
		{name: "a manifest that records no key", chain: []chainVersion{sealed("v3", ka), records("")}},
		{name: "a manifest that records an alias", chain: []chainVersion{sealed("v3", ka), records("alias/dataset")}},
		{name: "a manifest that records the key by its key ID", chain: []chainVersion{sealed("v3", ka), records("one")}},
		{name: "data and manifest stored before v0.44.0", chain: []chainVersion{sealed("v3", ka), oldData}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := buildChain(tc.chain)
			g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).FailReads()
			_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(chunkOf("v3"))})
			require.NoError(t, err)
			require.NoError(t, g.Err())
			require.NoError(t, g.CheckHead(context.Background()))
		})
	}
	t.Run("a genuine rotation", func(t *testing.T) {
		// v1's manifest records Ka and its data is under Ka; v2's records Kds,
		// and its data is under Kds; v3 is sealed under Kds over them.
		plain := func(id string, k ObjectEncryption) chainVersion {
			return chainVersion{id: id, manifest: sealedAt(k), data: sealedData(k), claim: k.KMSKeyID}
		}
		chain := []chainVersion{sealed("v3", kds), plain("v2", kds), plain("v1", ka)}
		f, c := buildChain(chain)
		g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).FailReads()
		_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(chunkOf("v3"))})
		require.Error(t, err, "a change of key, as before (#2515)")
		assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
		assert.Contains(t, err.Error(), "the data of upload v1, below the version it builds on, v2, is stored with "+
			"SSE-KMS under "+ka.KMSKeyID+" (object "+chunkOf("v1")+")")
		assert.NotContains(t, err.Error(), recordedMismatch2575, "each version's data is under the key it records")

		f, c = buildChain(chain)
		g = NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).TrustKeys([]string{ka.KMSKeyID, kds.KMSKeyID}).FailReads()
		_, err = g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(chunkOf("v3"))})
		require.NoError(t, err, "both keys trusted")
	})
}

// TestManifestStorageGuard_AWriterJudgesTheKeyAVersionsManifestRecords is
// #2575 for a writer. It judged a version below a sealed one by the key its
// data is stored under, as reads did, so a writer under Ka built on, or
// sealed over, a version whose manifest records Kds and whose data is under
// Ka: every read refuses that now. It judges the key the version records too:
// refused unless it is the writer's own or trusted.
func TestManifestStorageGuard_AWriterJudgesTheKeyAVersionsManifestRecords(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	sealed := chainVersion{id: "v3", encrypted: true, manifest: sealedAt(ka), data: sealedData(ka)}
	for _, tc := range []struct {
		name  string
		chain []chainVersion
		seals bool
	}{
		{name: "sealing over it", chain: []chainVersion{deletionOnly2515("d", ka), overwritten2575("v1", kds, ka)},
			seals: true},
		{name: "over a version sealed over it", chain: []chainVersion{sealed, deletionOnly2515("d", ka),
			overwritten2575("v1", kds, ka)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := buildChain(tc.chain)
			g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(c).Trust(true).
				WriterKeys([]string{ka.KMSKeyID}).WriterSeals(tc.seals)
			err := g.CheckChain(context.Background())
			require.Error(t, err, "a writer doesn't build on a version every read refuses")
			assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
			msg := err.Error()
			assert.Contains(t, msg, "the data of upload v1, "+chunkOf("v1")+", a plaintext version, is stored under KMS key "+
				ka.KMSKeyID+", "+recordedMismatch2575+kds.KMSKeyID)
			assert.Contains(t, msg, "--trust-manifest-key "+kds.KMSKeyID)

			f, c = buildChain(tc.chain)
			g = NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(c).Trust(true).
				TrustKeys([]string{kds.KMSKeyID}).WriterKeys([]string{ka.KMSKeyID}).WriterSeals(tc.seals)
			require.NoError(t, g.CheckChain(context.Background()), "the recorded key trusted")
			assert.True(t, strings.Contains(strings.Join(g.Notes(), "\n"), recordedMismatch2575+kds.KMSKeyID),
				"trusted on request, with a note: %v", g.Notes())
		})
	}
}
