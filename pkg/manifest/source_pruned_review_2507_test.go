package manifest

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// prunedChunk2507 is v1's second chunk, which a version prune compacted
// names with chunkOf("v1").
var prunedChunk2507 = UploadKey("p", "v1", "shard-0/chunk-1.tar.zst")

// compacted2507 is a version prune compacted after a deletion-only sync:
// plaintext, its manifest under ds, the dataset's key, and naming only v1's
// two chunks, pruned, the first stored under ds and the second as second.
func compacted2507(ds ObjectEncryption, second storedObject) chainVersion {
	return chainVersion{id: "v2", manifest: sealedAt(ds), claim: ds.KMSKeyID,
		foreign: []string{chunkOf("v1"), prunedChunk2507},
		extra:   map[string]storedObject{chunkOf("v1"): sealedAt(ds), prunedChunk2507: second}}
}

// read2507 reads keys through a guard of chain read from its head, as a
// restore does, and returns the first refusal.
func read2507(chain []chainVersion, trust bool, keys ...string) error {
	f, c := buildChain(chain)
	g := NewManifestStorageGuard(f, "b", "p", chain[0].id).Chain(c).FailReads().Trust(trust)
	for _, key := range keys {
		if _, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"),
			Key: aws.String(key)}); err != nil {
			return err
		}
	}
	return g.Err()
}

// verify2507 is plain verify of chain, read from its head.
func verify2507(chain []chainVersion) error {
	f, c := buildChain(chain)
	return NewManifestStorageGuard(f, "b", "p", chain[0].id).Chain(c).CheckHead(context.Background())
}

// write2507 is a writer's check of chain under writerKey, sealing the
// version it writes.
func write2507(chain []chainVersion, writerKey string) error {
	f, c := buildChain(chain)
	return NewManifestStorageGuard(f, "b", "p", chain[0].id).Chain(c).WriterKeys([]string{writerKey}).
		WriterSeals(true).CheckChain(context.Background())
}

// TestManifestStorageGuard_APrunedVersionDoesntVouchForThePrunedObjects pins
// the #2507 review's I1. A version prune compacted after a deletion-only sync
// is judged by the pruned versions' objects it names (#2495), and it vouched
// for all of them when the first was under its manifest's key, so the rest
// weren't judged: one of them stored again under another KMS key, which
// anyone who may write to the bucket can do with aws/s3, was served, through
// the compacted version and through a genuine encrypted version over it.
// Before #2495, which made the pruned objects the version's own, each was
// judged, and refused. None of them is its own, so it vouches for none.
func TestManifestStorageGuard_APrunedVersionDoesntVouchForThePrunedObjects(t *testing.T) {
	ds := sealedK2
	other := sealedAt(ObjectEncryption{Algorithm: "aws:kms",
		KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/aws-s3"})
	v3 := chainVersion{id: "v3", encrypted: true, manifest: sealedAt(ds), data: sealedData(ds), claim: ds.KMSKeyID}
	for _, tc := range []struct {
		name    string
		chain   []chainVersion
		keys    []string
		refused bool
	}{
		{name: "the compacted version read", chain: []chainVersion{compacted2507(ds, other)},
			keys: []string{chunkOf("v1"), prunedChunk2507}, refused: true},
		{name: "under an encrypted version", chain: []chainVersion{v3, compacted2507(ds, other)},
			keys: []string{chunkOf("v3"), chunkOf("v1"), prunedChunk2507}, refused: true},
		// The genuine dataset: each pruned object is under its key.
		{name: "each pruned object under the dataset's key", chain: []chainVersion{v3, compacted2507(ds, sealedAt(ds))},
			keys: []string{chunkOf("v3"), chunkOf("v1"), prunedChunk2507}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := read2507(tc.chain, false, tc.keys...)
			if !tc.refused {
				require.NoError(t, err)
				return
			}
			require.Error(t, err, "the pruned object stored again under another key is refused")
			assert.Contains(t, err.Error(), other.enc.KMSKeyID)
		})
	}
}

// TestManifestStorageGuard_APlantAtAPrunedVersionsIDDoesntHideItsObjects pins
// the #2507 review's I2. A plaintext manifest planted at the pruned version's
// upload ID, between an encrypted version and the compacted one, made the
// pruned objects that plant's, as the chain had a version of their upload:
// the compacted version had none to be judged by, plain verify passed v3,
// sealed under another key than the dataset's, with no word, and a read
// refused only the plant, which --trust-plaintext-manifest makes a note. A
// version names no data of one written after it, so the pruned objects are
// still the compacted version's evidence, and v3 is refused by its key.
func TestManifestStorageGuard_APlantAtAPrunedVersionsIDDoesntHideItsObjects(t *testing.T) {
	ds := sealedK2
	sseS3 := ObjectEncryption{Algorithm: "AES256"}
	chain := []chainVersion{
		{id: "v3", encrypted: true, manifest: sealedAt(sealedK1), data: sealedData(sealedK1), claim: sealedK1.KMSKeyID},
		{id: "v1", manifest: sealedAt(sseS3)}, // the plant, naming nothing
		compacted2507(ds, sealedAt(ds)),
	}
	for _, run := range []struct {
		what string
		err  error
	}{
		{"verify", verify2507(chain)},
		{"restore", read2507(chain, false, chunkOf("v3"), chunkOf("v1"))},
		{"restore with --trust-plaintext-manifest", read2507(chain, true, chunkOf("v3"), chunkOf("v1"))},
	} {
		t.Run(run.what, func(t *testing.T) {
			require.ErrorIs(t, run.err, ErrManifestKeyNotTrusted)
			assert.Contains(t, run.err.Error(), "upload v3's ")
			assert.Contains(t, run.err.Error(), ds.KMSKeyID)
		})
	}
}

// TestManifestStorageGuard_APlaintextHeadOverACompactedVersion pins what the
// #2507 review's N4 found #2495 fixed: a plaintext HEAD that names nothing,
// records no key and is stored under the bucket's SSE-S3 default, which
// needs no KMS key at all, over a compacted deletion-only version, was judged
// by no data, as the compacted version had none of its own, and was read by
// verify and restore and built on by a writer. It is judged by the pruned
// objects now, and refused.
func TestManifestStorageGuard_APlaintextHeadOverACompactedVersion(t *testing.T) {
	ds := sealedK2
	chain := []chainVersion{{id: "v3", manifest: sealedAt(ObjectEncryption{Algorithm: "AES256"})},
		compacted2507(ds, sealedAt(ds))}
	for _, run := range []struct {
		what string
		err  error
	}{
		{"verify", verify2507(chain)},
		{"restore", read2507(chain, false, chunkOf("v1"))},
		{"writer", write2507(chain, ds.KMSKeyID)},
	} {
		t.Run(run.what, func(t *testing.T) {
			require.ErrorIs(t, run.err, ErrManifestDowngrade)
			assert.Contains(t, run.err.Error(), "upload v3's ")
		})
	}
}

// TestManifestStorageGuard_ARotationPlantOverACompactedVersion pins the limit
// the #2507 review's N1 found, #2515: a read took a deletion-only version
// whose manifest is stored under the key the version over it is sealed under
// as a key change to that key (#2501), and so did it for a plant of both
// under a key the planter can use. v3, sealed under K1 over d, a planted
// deletion-only version stored under K1, over the compacted v2 under the
// dataset's key, was read with no word, as the same plant with d naming one
// object of its own under K1 was. With #2515, d is evidence as data under K1
// is, and the walk goes on below it to the pruned objects under the
// dataset's key: the reads refuse v3 too, as a writer under the dataset's
// key does.
func TestManifestStorageGuard_ARotationPlantOverACompactedVersion(t *testing.T) {
	ds := sealedK2
	chain := []chainVersion{
		{id: "v3", encrypted: true, manifest: sealedAt(sealedK1), data: sealedData(sealedK1), claim: sealedK1.KMSKeyID},
		{id: "d", manifest: sealedAt(sealedK1), claim: sealedK1.KMSKeyID},
		compacted2507(ds, sealedAt(ds)),
	}
	for what, err := range map[string]error{
		"verify":  verify2507(chain),
		"restore": read2507(chain, false, chunkOf("v3"), chunkOf("v1")),
	} {
		require.ErrorIs(t, err, ErrManifestKeyNotTrusted, what)
		assert.Contains(t, err.Error(), "upload v3's encrypted manifest", what)
		assert.Contains(t, err.Error(), "--trust-manifest-key "+ds.KMSKeyID, what)
	}
	require.ErrorIs(t, write2507(chain, ds.KMSKeyID), ErrManifestKeyNotTrusted, "a writer under the dataset's key")
}

// TestManifestStorageGuard_AFailedHEADOfARotationsManifestIsntAKeyChange pins
// the #2507 review's N2, as #2515 judges it. A HEAD of a deletion-only
// version's manifest that failed (a throttle, a 5xx) was taken to show no key
// change (#2501). A read's refusal stays a key change, which needs both keys
// trusted (round 2, M1:
// TestManifestStorageGuard_AFailedHEADOfARotationsManifestTrustsNoKey). The
// HEAD shows nothing either way, and with #2515 nothing it could show passes
// v3: v2's manifest under K2 is evidence as data under K2 is, and v1's data
// below it, under K1, is judged whatever v2 shows. So the refusal names K1,
// not the HEAD, nor says to run it again, as a retry is refused the same way
// (TestManifestStorageGuard_ARotationsFailedHEADIsNamedWhereARetryCanPassIt
// names it where one can pass). A writer under the new key refuses K1 as
// well, beside the version's own check that couldn't HEAD v2's manifest.
func TestManifestStorageGuard_AFailedHEADOfARotationsManifestIsntAKeyChange(t *testing.T) {
	throttled := &smithy.GenericAPIError{Code: "SlowDown", Message: "Please reduce your request rate"}
	rotation := UploadKey("p", "v2", ManifestFileNameGZ)
	v1 := chainVersion{id: "v1", manifest: sealedAt(sealedK1), data: sealedData(sealedK1), claim: sealedK1.KMSKeyID}
	v2 := chainVersion{id: "v2", manifest: sealedAt(sealedK2), claim: sealedK2.KMSKeyID}
	v3 := chainVersion{id: "v3", encrypted: true, manifest: sealedAt(sealedK2), data: sealedData(sealedK2)}
	guard := func(chain []chainVersion) *ManifestStorageGuard {
		f, c := buildChain(chain)
		f.headErr = map[string]error{rotation: throttled}
		return NewManifestStorageGuard(f, "b", "p", chain[0].id).Chain(c)
	}

	retry := "But first run it again"
	err := guard([]chainVersion{v3, v2, v1}).CheckHead(context.Background())
	require.ErrorIs(t, err, ErrManifestKeyNotTrusted, "verify")
	assert.Contains(t, err.Error(), "--trust-manifest-key "+sealedK1.KMSKeyID, "verify")
	assert.NotContains(t, err.Error(), retry, "verify")

	g := guard([]chainVersion{v3, v2, v1}).FailReads()
	_, err = g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"),
		Key: aws.String(chunkOf("v3"))})
	require.ErrorIs(t, err, ErrManifestKeyNotTrusted, "restore")
	assert.Contains(t, err.Error(), "upload v3's encrypted manifest", "restore")
	assert.Contains(t, err.Error(), "--trust-manifest-key "+sealedK1.KMSKeyID, "restore")
	assert.NotContains(t, err.Error(), retry, "restore")

	err = guard([]chainVersion{v2, v1}).WriterKeys([]string{sealedK2.KMSKeyID}).WriterSeals(true).
		CheckChain(context.Background())
	require.ErrorIs(t, err, ErrManifestKeyNotTrusted, "writer: K1, below v2")
	assert.Contains(t, err.Error(), "the data of upload v1, "+chunkOf("v1"), "writer")
	require.ErrorIs(t, err, ErrManifestUnchecked, "writer: v2's own check")
	assert.Contains(t, err.Error(), "SlowDown", "writer")
}

// TestManifestStorageGuard_AFailedHEADOfARotationsManifestTrustsNoKey pins
// the #2507 review round 2's M1. N2's fix ended the walk at the failed HEAD,
// so --trust-plaintext-manifest, which makes a plaintext manifest that
// couldn't be checked a note, got past the key the walk would have reached
// below it: a writer under the new key built over data under the old one,
// which it doesn't trust, and a read trusting only the new key got past a
// key change that needs both. --trust-plaintext-manifest doesn't trust a
// key. A HEAD that failed as for an SSE-C object stored over the manifest
// (a 400) does as a throttle does. With #2515 the walk judges v1's key past
// v2 whatever v2 shows, so the writer refuses K1, as it would were the HEAD
// to pass, and the refusals don't name the HEAD, which changes nothing.
func TestManifestStorageGuard_AFailedHEADOfARotationsManifestTrustsNoKey(t *testing.T) {
	rotation := UploadKey("p", "v2", ManifestFileNameGZ)
	v1 := chainVersion{id: "v1", manifest: sealedAt(sealedK1), data: sealedData(sealedK1), claim: sealedK1.KMSKeyID}
	v2 := chainVersion{id: "v2", manifest: sealedAt(sealedK2), claim: sealedK2.KMSKeyID}
	v3 := chainVersion{id: "v3", encrypted: true, manifest: sealedAt(sealedK2), data: sealedData(sealedK2)}
	for _, failed := range []error{
		&smithy.GenericAPIError{Code: "SlowDown", Message: "Please reduce your request rate"},
		&smithy.GenericAPIError{Code: "BadRequest", Message: "Bad Request"},
	} {
		guard := func(chain []chainVersion) *ManifestStorageGuard {
			f, c := buildChain(chain)
			f.headErr = map[string]error{rotation: failed}
			return NewManifestStorageGuard(f, "b", "p", chain[0].id).Chain(c).Trust(true)
		}
		code := failed.(*smithy.GenericAPIError).Code
		read := func(trusted ...string) error {
			g := guard([]chainVersion{v3, v2, v1}).FailReads().TrustKeys(trusted)
			_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"),
				Key: aws.String(chunkOf("v3"))})
			return err
		}

		t.Run(code+"/a writer under the new key", func(t *testing.T) {
			err := guard([]chainVersion{v2, v1}).WriterKeys([]string{sealedK2.KMSKeyID}).WriterSeals(true).
				CheckChain(context.Background())
			require.ErrorIs(t, err, ErrManifestKeyNotTrusted, "K1, which the flag doesn't trust")
			assert.Contains(t, err.Error(), "the data of upload v1, "+chunkOf("v1"))
			assert.Contains(t, err.Error(), "--trust-manifest-key "+sealedK1.KMSKeyID)
		})
		t.Run(code+"/a restore trusting the new key", func(t *testing.T) {
			err := read(sealedK2.KMSKeyID)
			require.ErrorIs(t, err, ErrManifestKeyNotTrusted, "a key change, which needs both keys")
			msg := err.Error()
			assert.Contains(t, msg, sealedK1.KMSKeyID, "it names the key below")
			assert.NotContains(t, msg, "But first run it again", "a retry is refused the same way")
		})
		t.Run(code+"/a restore trusting both keys", func(t *testing.T) {
			require.NoError(t, read(sealedK1.KMSKeyID, sealedK2.KMSKeyID))
		})
	}
}

// TestManifestStorageGuard_APlantAtAPrunedVersionsIDDoesntHideADeferredRead
// is the #2507 review's I2 for a read. The pruned objects missing as the
// chain is judged leave v3 to be judged as each is read (#2495), and the
// plant, at the pruned version's upload ID, decides what is read of them:
// v3 had been left to the compacted version, so the read judged only the
// plant, a plaintext manifest, which --trust-plaintext-manifest makes a
// note, and served the object under another key than v3's through it.
//
// #2569: the compacted version unseen below v3 leaves v3 unchecked for
// every read, whatever is trusted, so neither read is served.
func TestManifestStorageGuard_APlantAtAPrunedVersionsIDDoesntHideADeferredRead(t *testing.T) {
	ds := sealedK2
	chain := []chainVersion{
		{id: "v3", encrypted: true, manifest: sealedAt(sealedK1), data: sealedData(sealedK1), claim: sealedK1.KMSKeyID},
		{id: "v1", manifest: sealedAt(ObjectEncryption{Algorithm: "AES256"})}, // the plant, naming nothing
		compacted2507(ds, sealedAt(ds)),
	}
	f, c := buildChain(chain)
	pruned := map[string]storedObject{}
	for _, k := range []string{chunkOf("v1"), prunedChunk2507} {
		pruned[k] = f.objects[k]
		delete(f.objects, k)
	}
	g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).FailReads().Trust(true)
	_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"),
		Key: aws.String(chunkOf("v3"))})
	assertUnseenBelow2569(t, err, "v3", "v2") // nothing at or below v3's parent was seen
	for k, o := range pruned {
		f.objects[k] = o
	}
	_, err = g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"),
		Key: aws.String(chunkOf("v1"))})
	assertUnseenBelow2569(t, err, "v3", "v2")
}
