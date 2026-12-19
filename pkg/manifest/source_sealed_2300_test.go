package manifest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sealedKeys2300 are the keys of #2300's guard tests.
var (
	sealedK1  = ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/one"}
	sealedK2  = ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/two"}
	sealedK3  = ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/three"}
	sealedNow = kmsManifestsSince.Add(time.Hour)
)

func sealedAt(e ObjectEncryption) storedObject { return storedObject{e, sealedNow} }
func sealedData(e ObjectEncryption) *storedObject {
	o := sealedAt(e)
	return &o
}

// TestManifestStorageGuard_JudgesEncryptedVersionsByTheirKey pins #2300. The
// guard didn't judge a version whose manifest is encrypted: its envelope was
// taken to authenticate it. But the envelope shows only that its writer could
// use the key that unwrapped its data key, and a reader may decrypt with keys
// its datasets don't use. So a manifest resealed under another key, or one
// planted from v2's metadata alone, decided what verify --deep and restore
// read. An encrypted version must now be sealed under the dataset's key: the
// key of the version it builds on, or, where none shows one, the key its own
// data is stored under. A key it is told to trust (--trust-manifest-key) is
// noted instead; --trust-plaintext-manifest doesn't touch it.
func TestManifestStorageGuard_JudgesEncryptedVersionsByTheirKey(t *testing.T) {
	k1, k2, k3 := sealedK1, sealedK2, sealedK3
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	at, data := sealedAt, sealedData
	// before is how a manifest object stored before v0.44.0 is dated: until
	// v0.43.0 some --kms-key-id uploads stored their data under the bucket's
	// default encryption (#946).
	before := func(e ObjectEncryption) storedObject { return storedObject{e, kmsManifestsSince.Add(-time.Hour)} }
	// oldData is how an upload's data object stored then is dated: before its
	// manifest.
	oldData := func(e ObjectEncryption) *storedObject { return &storedObject{e, kmsManifestsSince.Add(-2 * time.Hour)} }
	// rootData is where a release up to v0.30.0 stored a direct upload's
	// file: at the prefix root (#591).
	const rootData = "p/data.bin"
	bucketKey := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/bucket-default"}
	mrkWest := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/mrk-1"}
	mrkEast := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-east-1:111122223333:key/mrk-1"}

	tests := []struct {
		name      string
		chain     []chainVersion
		read      []string
		trust     bool
		trustKeys []string
		wantRefus string // the version refused, "" for none
		wantWant  string // the key it was judged against
		wantNote  string
	}{
		{name: "a chain sealed under one key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), data: data(k1)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			read: []string{chunkOf("v2"), chunkOf("v1")}},
		{name: "repro 1: v2 resealed under another key, naming its own data",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2), data: data(k1)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			read: []string{chunkOf("v1"), chunkOf("v2")}, wantRefus: "v2", wantWant: k1.KMSKeyID},
		{name: "repro 2: a version planted from metadata, naming no data",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			read: []string{chunkOf("v1")}, wantRefus: "v2", wantWant: k1.KMSKeyID},
		{name: "the same, its manifest object stored under the dataset's key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), sealed: k2.KMSKeyID},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			read: []string{chunkOf("v1")}, wantRefus: "v2", wantWant: k1.KMSKeyID},
		{name: "a rotation: a version sealed under a new key, with data under it",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2), data: data(k2)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			read: []string{chunkOf("v2"), chunkOf("v1")}, wantRefus: "v2", wantWant: k1.KMSKeyID},
		// #2415: a change of key is trusted only when both keys are. Trusting
		// the new key alone accepted the old version under any key.
		{name: "the rotation, its new key trusted",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2), data: data(k2)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			read: []string{chunkOf("v2"), chunkOf("v1")}, trustKeys: []string{k2.KMSKeyID}, wantRefus: "v2",
			wantWant: k1.KMSKeyID},
		{name: "the rotation, both keys trusted",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2), data: data(k2)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			read: []string{chunkOf("v2"), chunkOf("v1")}, trustKeys: []string{k2.KMSKeyID, k1.KMSKeyID},
			wantNote: "trusted on request (--trust-manifest-key " + k1.KMSKeyID + " and " + k2.KMSKeyID + ")"},
		{name: "a deletion-only rotation (#2194's), its new key trusted",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: at(k2), data: data(k2)},
				{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			read: []string{chunkOf("v3"), chunkOf("v1")}, trustKeys: []string{k2.KMSKeyID}, wantRefus: "v2",
			wantWant: k1.KMSKeyID},
		{name: "a deletion-only rotation (#2194's), both keys trusted",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: at(k2), data: data(k2)},
				{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			read: []string{chunkOf("v3"), chunkOf("v1")}, trustKeys: []string{k1.KMSKeyID, k2.KMSKeyID},
			wantNote: "trusted on request"},
		{name: "trusting another key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			read: []string{chunkOf("v1")}, trustKeys: []string{k3.KMSKeyID}, wantRefus: "v2", wantWant: k1.KMSKeyID},
		{name: "trusting the dataset's old key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			read: []string{chunkOf("v1")}, trustKeys: []string{k1.KMSKeyID}, wantRefus: "v2", wantWant: k1.KMSKeyID},
		{name: "--trust-plaintext-manifest doesn't trust a key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			read: []string{chunkOf("v1")}, trust: true, wantRefus: "v2", wantWant: k1.KMSKeyID},
		{name: "a planted ancestor, refused through its child",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: at(k1), data: data(k1)},
				{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			read: []string{chunkOf("v3")}, wantRefus: "v3", wantWant: k2.KMSKeyID},
		{name: "a single version resealed under another key",
			chain: []chainVersion{{id: "v1", encrypted: true, manifest: at(k2), data: data(k1)}},
			read:  []string{chunkOf("v1")}, wantRefus: "v1", wantWant: k1.KMSKeyID},
		{name: "a single version sealed under the key of its data",
			chain: []chainVersion{{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			read:  []string{chunkOf("v1")}},
		{name: "a single version whose data is under the AWS managed key",
			chain: []chainVersion{{id: "v1", encrypted: true, manifest: at(k1),
				data: data(ObjectEncryption{Algorithm: "aws:kms"})}},
			read: []string{chunkOf("v1")}, wantRefus: "v1"},
		{name: "a single version stored before v0.44.0, its data under the bucket's default key",
			chain: []chainVersion{{id: "v1", encrypted: true, manifest: before(k1), data: oldData(bucketKey)}},
			read:  []string{chunkOf("v1")}, wantNote: "before v0.44.0"},
		{name: "the same, over a version stored then",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: before(k1), data: oldData(bucketKey)},
				{id: "v1", encrypted: true, manifest: before(k1), data: oldData(bucketKey)}},
			read: []string{chunkOf("v2"), chunkOf("v1")}, wantNote: "before v0.44.0"},
		// #2300 review: the data is dated too. An object stored since v0.44.0
		// wasn't stored by the release that wrote a manifest before it, which
		// stores its data first.
		{name: "the same, its data stored since v0.44.0",
			chain: []chainVersion{{id: "v1", encrypted: true, manifest: before(k1), data: data(bucketKey)}},
			read:  []string{chunkOf("v1")}, wantRefus: "v1", wantWant: bucketKey.KMSKeyID},
		{name: "a version stored before v0.44.0 sealed under another key than the one it builds on",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: before(k2), data: data(bucketKey)},
				{id: "v1", encrypted: true, manifest: before(k1), data: data(bucketKey)}},
			read: []string{chunkOf("v1")}, wantRefus: "v2", wantWant: k1.KMSKeyID},
		// #2300 review: no CargoShip writer since v0.51.0 (#946, #1527) stores an
		// encrypted version's data outside KMS, so a planted one naming objects anyone
		// may write under SSE-S3 is refused, as one under another key is.
		{name: "a single version whose data isn't under a KMS key",
			chain: []chainVersion{{id: "v1", encrypted: true, manifest: at(k1), data: data(sses3)}},
			read:  []string{chunkOf("v1")}, wantRefus: "v1"},
		{name: "the same, stored before v0.44.0",
			chain: []chainVersion{{id: "v1", encrypted: true, manifest: before(k1), data: oldData(sses3)}},
			read:  []string{chunkOf("v1")}, wantNote: "before v0.44.0"},
		{name: "the same, over a plaintext version whose data isn't under a KMS key either",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2), data: data(sses3)},
				{id: "v1", manifest: at(sses3), data: data(sses3)}},
			read: []string{chunkOf("v2"), chunkOf("v1")}, wantRefus: "v2"},
		{name: "an object of its own outside KMS, read through a version over one sealed under its key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), data: data(sses3)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			read: []string{chunkOf("v1"), chunkOf("v2")}, wantRefus: "v2"},
		{name: "a version that names another upload's objects outside KMS",
			chain: []chainVersion{{id: "x", encrypted: true, manifest: at(k2), foreign: []string{chunkOf("z")},
				extra: map[string]storedObject{chunkOf("z"): at(sses3), UploadKey("p", "z", EncryptedManifestFileNameGZ): at(k1)}}},
			read: []string{chunkOf("z")}, wantRefus: "x"},
		// #2300 review: one that names an object stored since v0.44.0 under
		// the root of a version stored before isn't noted for that version's
		// age: anyone who may write to the bucket can store one there.
		{name: "a version that names an object planted under the root of a version stored before v0.44.0",
			chain: []chainVersion{{id: "x", encrypted: true, manifest: at(k2), foreign: []string{chunkOf("z")},
				extra: map[string]storedObject{chunkOf("z"): at(sses3), UploadKey("p", "z", ManifestFileNameGZ): before(sses3)}}},
			read: []string{chunkOf("z")}, wantRefus: "x"},
		{name: "the same under a KMS key",
			chain: []chainVersion{{id: "x", encrypted: true, manifest: at(k2), foreign: []string{chunkOf("z")},
				extra: map[string]storedObject{chunkOf("z"): at(bucketKey), UploadKey("p", "z", ManifestFileNameGZ): before(bucketKey)}}},
			read: []string{chunkOf("z")}, wantRefus: "x", wantWant: bucketKey.KMSKeyID},
		// #2300 review 2: nor for that version's own data. No genuine
		// encrypted version names another upload's objects (prune refuses an
		// encrypted dataset), so the note is only for data a version wrote.
		{name: "a version that names the data of a version stored before v0.44.0",
			chain: []chainVersion{{id: "x", encrypted: true, manifest: at(k2), foreign: []string{chunkOf("z")},
				extra: map[string]storedObject{chunkOf("z"): *oldData(sses3), UploadKey("p", "z", ManifestFileNameGZ): before(sses3)}}},
			read: []string{chunkOf("z")}, wantRefus: "x"},
		// #2300 review 2: releases up to v0.30.0 stored a direct upload's
		// objects at the prefix root (#591). One an older version names there
		// is that version's, not the upload read's.
		{name: "a v0.30.0 encrypted direct upload, its data at the prefix root",
			chain: []chainVersion{{id: "v1", encrypted: true, manifest: before(k1), foreign: []string{rootData},
				extra: map[string]storedObject{rootData: *oldData(sses3)}}},
			read: []string{rootData}, wantNote: "before v0.44.0"},
		{name: "an encrypted version over a v0.30.0 direct upload, its data at the prefix root",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), data: data(k1)},
				{id: "v1", manifest: before(sses3), foreign: []string{rootData}, extra: map[string]storedObject{rootData: *oldData(sses3)}}},
			read: []string{chunkOf("v2"), rootData}},
		// #2300 review 3: that data under a KMS key is the evidence the
		// encrypted version is judged by, as an ancestor's own data under its
		// root is: another key, here dated before v0.44.0, is noted.
		{name: "the same, that data under the bucket's default key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), data: data(k1)},
				{id: "v1", manifest: before(bucketKey), foreign: []string{rootData},
					extra: map[string]storedObject{rootData: *oldData(bucketKey)}}},
			read: []string{chunkOf("v2"), rootData}, wantNote: "before v0.44.0"},
		// #2300 review 3: a version planted from metadata over such an
		// upload, naming no data, is judged by that data. The review-2 fix
		// judged the object by its own version alone, so nothing judged it.
		{name: "a version planted from metadata over a direct upload, its data at the prefix root",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", manifest: at(k1), foreign: []string{rootData}, extra: map[string]storedObject{rootData: at(k1)}}},
			read: []string{rootData}, wantRefus: "v2", wantWant: k1.KMSKeyID},
		{name: "the same, over a v0.30.0 one",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", manifest: before(k1), foreign: []string{rootData}, extra: map[string]storedObject{rootData: *oldData(k1)}}},
			read: []string{rootData}, wantNote: "before v0.44.0"},
		{name: "the genuine version over it, sealed under its key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1)},
				{id: "v1", manifest: at(k1), foreign: []string{rootData}, extra: map[string]storedObject{rootData: at(k1)}}},
			read: []string{rootData}},
		{name: "an encrypted version over a v0.30.0 encrypted direct upload, its data at the prefix root",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), data: data(k1)},
				{id: "v1", encrypted: true, manifest: before(k1), foreign: []string{rootData},
					extra: map[string]storedObject{rootData: *oldData(sses3)}}},
			read: []string{chunkOf("v2"), rootData}, wantNote: "before v0.44.0"},
		{name: "a version that names such data as its own",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2), foreign: []string{rootData}},
				{id: "v1", manifest: before(sses3), foreign: []string{rootData}, extra: map[string]storedObject{rootData: *oldData(sses3)}}},
			read: []string{rootData}, wantRefus: "v2"},
		// #2300 review 3: before #591 a direct upload overwrote the object at
		// PREFIX/relpath of a file it uploaded again, so each version of a
		// v0.30.0 chain that changed a file names one object, which any of
		// them may have written: each is dated by its own manifest.
		{name: "a v0.30.0 encrypted chain whose newer version stored a file again at the prefix root",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: before(k1), foreign: []string{rootData},
				extra: map[string]storedObject{rootData: *oldData(sses3)}},
				{id: "v1", encrypted: true, manifest: before(k1), foreign: []string{rootData}}},
			read: []string{rootData}, wantNote: "before v0.44.0"},
		{name: "the same, that object under the bucket's default key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: before(k1), foreign: []string{rootData},
				extra: map[string]storedObject{rootData: *oldData(bucketKey)}},
				{id: "v1", encrypted: true, manifest: before(k1), foreign: []string{rootData}}},
			read: []string{rootData}, wantNote: "before v0.44.0"},
		{name: "a sync with --encrypt-manifest today over that chain",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: at(k1), data: data(k1)},
				{id: "v2", encrypted: true, manifest: before(k1), foreign: []string{rootData},
					extra: map[string]storedObject{rootData: *oldData(sses3)}},
				{id: "v1", encrypted: true, manifest: before(k1), foreign: []string{rootData}}},
			read: []string{chunkOf("v3"), rootData}, wantNote: "before v0.44.0"},
		{name: "a v0.30.0 plaintext version that stored it again, over an encrypted one",
			chain: []chainVersion{{id: "v2", manifest: before(sses3), foreign: []string{rootData},
				extra: map[string]storedObject{rootData: *oldData(sses3)}},
				{id: "v1", encrypted: true, manifest: before(k1), foreign: []string{rootData}}},
			read: []string{rootData}, wantNote: "before v0.44.0"},
		// That object is the newest one's own data, not an older one's: a
		// read of the newest one's files alone doesn't judge the older one by
		// it, as a key rotation stored it under the new key.
		{name: "an older version isn't judged by the object a newer one stored over its file",
			chain: []chainVersion{{id: "v2", manifest: at(k2), data: data(k2), foreign: []string{rootData},
				extra: map[string]storedObject{rootData: at(k2)}},
				{id: "v1", manifest: at(k1), foreign: []string{rootData}}},
			read: []string{chunkOf("v2")}},
		{name: "a version that names such an object, planted under an older one",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: before(k1), foreign: []string{rootData},
				extra: map[string]storedObject{rootData: *oldData(sses3)}},
				{id: "v1", encrypted: true, manifest: at(k1), foreign: []string{rootData}}},
			read: []string{rootData}, wantRefus: "v1"},
		// #2300 review 2: the way past a refusal for data outside KMS that
		// is the dataset's (a resume before v0.51.0 that added the key, #1527).
		{name: "data outside KMS, the dataset's key trusted",
			chain: []chainVersion{{id: "v1", encrypted: true, manifest: at(k1), data: data(sses3)}},
			read:  []string{chunkOf("v1")}, trustKeys: []string{k1.KMSKeyID}, wantNote: "trusted on request"},
		// #2300 review: the data's age is its own version's. A version whose
		// manifest was stored before v0.44.0 may have its data under the
		// bucket's default encryption (#946), so that data shows no key.
		{name: "an encrypted version over a plaintext one stored before v0.44.0, its data under the bucket's default key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), data: data(k1)},
				{id: "v1", manifest: before(bucketKey), data: oldData(bucketKey)}},
			read: []string{chunkOf("v2"), chunkOf("v1")}, wantNote: "before v0.44.0"},
		{name: "the same, under an encrypted version below it",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: at(k1), data: data(k1)},
				{id: "v2", manifest: before(bucketKey), data: oldData(bucketKey)},
				{id: "v1", encrypted: true, manifest: before(k2), data: oldData(bucketKey)}},
			read: []string{chunkOf("v3")}, wantRefus: "v3", wantWant: k2.KMSKeyID},
		{name: "the same, the data below stored since v0.44.0",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), data: data(k1)},
				{id: "v1", manifest: before(bucketKey), data: data(bucketKey)}},
			read: []string{chunkOf("v2")}, wantRefus: "v2", wantWant: bucketKey.KMSKeyID},
		{name: "the same, its data under another key since v0.44.0",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), data: data(k1)},
				{id: "v1", manifest: at(bucketKey), data: data(bucketKey)}},
			read: []string{chunkOf("v2")}, wantRefus: "v2", wantWant: bucketKey.KMSKeyID},
		{name: "a version that names another upload's objects under another key",
			chain: []chainVersion{{id: "x", encrypted: true, manifest: at(k2), foreign: []string{chunkOf("z")},
				extra: map[string]storedObject{chunkOf("z"): at(k1), UploadKey("p", "z", EncryptedManifestFileNameGZ): at(k1)}}},
			read: []string{chunkOf("z")}, wantRefus: "x", wantWant: k1.KMSKeyID},
		{name: "a compacted version with an encrypted manifest, after a key change",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2), data: data(k2),
				foreign: []string{chunkOf("v1")}, extra: map[string]storedObject{chunkOf("v1"): at(k1)}}},
			read: []string{chunkOf("v2"), chunkOf("v1")}, wantRefus: "v2", wantWant: k1.KMSKeyID},
		{name: "an encrypted version over a plaintext one under another key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", manifest: at(k1), data: data(k1)}},
			read: []string{chunkOf("v1")}, wantRefus: "v2", wantWant: k1.KMSKeyID},
		{name: "an encrypted version over a plaintext one under its key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), data: data(k1)},
				{id: "v1", manifest: at(k1), data: data(k1)}},
			read: []string{chunkOf("v2"), chunkOf("v1")}},
		{name: "an encrypted version over a dataset with no KMS key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), data: data(k1)},
				{id: "v1", manifest: at(sses3), data: data(sses3)}},
			read: []string{chunkOf("v2"), chunkOf("v1")}},
		{name: "an encrypted version over plaintext ones, under the key of an encrypted one below",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: at(k2)},
				{id: "v2", manifest: at(sses3), data: data(sses3)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			read: []string{chunkOf("v1")}, wantRefus: "v3", wantWant: k1.KMSKeyID},
		{name: "a multi-region key's replica",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(mrkEast), data: data(mrkEast)},
				{id: "v1", encrypted: true, manifest: at(mrkWest), data: data(mrkWest)}},
			read: []string{chunkOf("v2"), chunkOf("v1")}},
		{name: "a key reported as its key ID",
			chain: []chainVersion{{id: "v1", encrypted: true, manifest: at(k1),
				data: data(ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "one"})}},
			read: []string{chunkOf("v1")}},
		// #2300 review: KMS didn't say which key opened it, so nothing shows
		// it is the dataset's.
		{name: "a version the read opened without learning its key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2), unsealed: true},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			read: []string{chunkOf("v1")}, wantRefus: "v2"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, failReads := range []bool{false, true} {
				f, chain := buildChain(tc.chain)
				g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(chain).Trust(tc.trust).TrustKeys(tc.trustKeys)
				if failReads {
					g.FailReads()
				}
				var readErr error
				for _, key := range tc.read {
					if _, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(key)}); err != nil {
						readErr = err
					}
				}
				if tc.wantRefus == "" {
					require.NoError(t, readErr)
					require.NoError(t, g.Err())
					if tc.wantNote == "" {
						assert.Empty(t, g.Notes())
					} else {
						require.NotEmpty(t, g.Notes())
						assert.Contains(t, g.Notes()[0], tc.wantNote)
					}
					continue
				}
				var ke *ManifestKeyError
				require.ErrorAs(t, g.Err(), &ke)
				assert.Equal(t, tc.wantRefus, ke.UploadID)
				assert.Equal(t, tc.wantWant, ke.Want)
				assert.ErrorIs(t, g.Err(), ErrManifestKeyNotTrusted)
				assert.ErrorIs(t, g.Err(), ErrManifestDowngrade)
				assert.Contains(t, g.Err().Error(), "it is not trusted")
				assert.Contains(t, g.Err().Error(), "--trust-manifest-key "+ke.Key)
				if failReads {
					assert.ErrorIs(t, readErr, ErrManifestKeyNotTrusted, "a read through a refused chain fails")
				} else {
					assert.NoError(t, readErr, "without FailReads the read goes ahead")
				}
			}
		})
	}
}

// TestManifestStorageGuard_RefusesASealedVersionBeforeServingData pins that a
// read through a version sealed under another key is refused before any data
// is served, as a plaintext one is (#1615): restore writes nothing from it.
func TestManifestStorageGuard_RefusesASealedVersionBeforeServingData(t *testing.T) {
	f, chain := buildChain([]chainVersion{{id: "v2", encrypted: true, manifest: sealedAt(sealedK2), data: sealedData(sealedK1)},
		{id: "v1", encrypted: true, manifest: sealedAt(sealedK1), data: sealedData(sealedK1)}})
	g := NewManifestStorageGuard(f, "b", "p", "v2").Chain(chain).FailReads()
	_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(chunkOf("v1"))})
	assert.ErrorIs(t, err, ErrManifestKeyNotTrusted, "the first object read, an ancestor's under the dataset's key, isn't served")
}

// TestManifestStorageGuard_ManifestKeyErrorSays pins what a refusal says: the
// two keys, which version showed the dataset's, and the way past it.
func TestManifestStorageGuard_ManifestKeyErrorSays(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  *ManifestKeyError
		want []string
	}{
		{name: "against the encrypted version it builds on",
			err: &ManifestKeyError{UploadID: "v2", Location: "s3://b/m", Key: "K2", Want: "K1", Parent: "v1", Sealed: true},
			want: []string{"upload v2's encrypted manifest s3://b/m is sealed under KMS key K2, but upload v1, the version it " +
				"builds on, is sealed under K1.", "it is not trusted; a change of key is trusted only when both keys are. If K1 " +
				"and K2 are both keys of this dataset (a move from K1 to K2, as a sync with --kms-key-id K2 after one with K1 " +
				"makes), pass --trust-manifest-key K1 --trust-manifest-key K2. If either isn't a key you know, someone else " +
				"sealed or stored that version, and the dataset was tampered with"}},
		{name: "against an encrypted version below a plaintext one",
			err:  &ManifestKeyError{UploadID: "v3", Location: "s3://b/m", Key: "K2", Want: "K1", Parent: "v2", Below: "v1", Sealed: true},
			want: []string{"but upload v1, below the version it builds on, v2, is sealed under K1."}},
		{name: "against the data of the plaintext version it builds on",
			err: &ManifestKeyError{UploadID: "v2", Location: "s3://b/m", Key: "K2", Want: "K1", Parent: "v1", Below: "v1",
				DataKey: "p/uploads/v1/c"},
			want: []string{"but the data of upload v1, the version it builds on, is stored with SSE-KMS under K1 (object p/uploads/v1/c)."}},
		{name: "against its own data",
			err:  &ManifestKeyError{UploadID: "v1", Location: "s3://b/m", Key: "K2", Want: "K1", DataKey: "p/uploads/v1/c"},
			want: []string{"but it names data stored with SSE-KMS under K1 (object p/uploads/v1/c)."}},
		{name: "against another version's data under the AWS managed key",
			err:  &ManifestKeyError{UploadID: "x", Location: "s3://b/m", Key: "K2", DataKey: "p/uploads/z/c", DataUploadID: "z"},
			want: []string{"but it names data stored with SSE-KMS under the AWS managed key (object p/uploads/z/c, of upload z).", "(a sync with --kms-key-id K2), pass"}},
		{name: "against its own data outside KMS",
			err: &ManifestKeyError{UploadID: "v1", Location: "s3://b/m", Key: "K2", DataKey: "p/uploads/v1/c",
				Data: &ObjectEncryption{Algorithm: "AES256"}},
			want: []string{"but it names data stored with SSE-S3 (AES256), not under a KMS key (object p/uploads/v1/c).",
				"if that data is this dataset's", "store it again under K2 (aws s3 cp with --sse aws:kms --sse-kms-key-id K2), " +
					"or pass --trust-manifest-key K2"}},
		{name: "against the data outside KMS of the plaintext version it builds on",
			err: &ManifestKeyError{UploadID: "v2", Location: "s3://b/m", Key: "K2", Parent: "v1", Below: "v1",
				DataKey: "p/uploads/v1/c", Data: &ObjectEncryption{}},
			want: []string{"but the data of upload v1, the version it builds on, is stored with no server-side encryption reported (object p/uploads/v1/c)."}},
		{name: "a key KMS didn't report",
			err: &ManifestKeyError{UploadID: "v1", Location: "s3://b/m"},
			want: []string{"upload v1's encrypted manifest s3://b/m was read, but KMS didn't report which key unwrapped its data key",
				"so it is not trusted; --trust-manifest-key can't name a key that wasn't reported"}},
		{name: "unchecked",
			err:  &ManifestKeyError{UploadID: "v1", Location: "s3://b/m", Key: "K2", Err: errors.New("HEAD failed")},
			want: []string{"is sealed under KMS key K2, and couldn't be checked against how the data it reads is stored: HEAD failed."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, w := range tc.want {
				assert.Contains(t, tc.err.Error(), w)
			}
			assert.ErrorIs(t, tc.err, ErrManifestKeyNotTrusted)
			assert.ErrorIs(t, tc.err, ErrManifestDowngrade)
		})
	}
}

// TestManifestStorageGuard_CheckHeadJudgesTheKeys pins #2300 for plain
// verify: the newest version is judged as a read judges it, and every older
// encrypted version against the encrypted version it builds on, which takes
// no request.
func TestManifestStorageGuard_CheckHeadJudgesTheKeys(t *testing.T) {
	for _, tc := range []struct {
		name      string
		chain     []chainVersion
		wantRefus string
		wantHeads int
	}{
		{name: "a chain sealed under one key: no HEAD, each judged by the one it builds on",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: sealedAt(sealedK1), data: sealedData(sealedK1)},
				{id: "v2", encrypted: true, manifest: sealedAt(sealedK1), data: sealedData(sealedK1)},
				{id: "v1", encrypted: true, manifest: sealedAt(sealedK1), data: sealedData(sealedK1)}},
			wantHeads: 0},
		{name: "the HEAD resealed",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: sealedAt(sealedK2), data: sealedData(sealedK1)},
				{id: "v1", encrypted: true, manifest: sealedAt(sealedK1), data: sealedData(sealedK1)}},
			wantRefus: "v2"},
		{name: "an older version planted, under a HEAD planted over it",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: sealedAt(sealedK2)},
				{id: "v2", encrypted: true, manifest: sealedAt(sealedK2)},
				{id: "v1", encrypted: true, manifest: sealedAt(sealedK1), data: sealedData(sealedK1)}},
			wantRefus: "v2"},
		{name: "a single version resealed: a HEAD of its data, which was stored since v0.44.0, so none of its manifest",
			chain:     []chainVersion{{id: "v1", encrypted: true, manifest: sealedAt(sealedK2), data: sealedData(sealedK1)}},
			wantRefus: "v1", wantHeads: 1},
		{name: "the same, its data stored before v0.44.0: and one of its manifest for when it was stored",
			chain: []chainVersion{{id: "v1", encrypted: true, manifest: sealedAt(sealedK2),
				data: &storedObject{sealedK1, kmsManifestsSince.Add(-time.Hour)}}},
			wantRefus: "v1", wantHeads: 2},
		{name: "a single version whose data is outside KMS",
			chain: []chainVersion{{id: "v1", encrypted: true, manifest: sealedAt(sealedK1),
				data: sealedData(ObjectEncryption{Algorithm: "AES256"})}},
			wantRefus: "v1"},
		{name: "a single version the read opened without learning its key",
			chain:     []chainVersion{{id: "v1", encrypted: true, manifest: sealedAt(sealedK1), data: sealedData(sealedK1), unsealed: true}},
			wantRefus: "v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, chain := buildChain(tc.chain)
			g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(chain)
			err := g.CheckHead(context.Background())
			if tc.wantRefus == "" {
				require.NoError(t, err)
				assert.Equal(t, tc.wantHeads, f.heads, "HEAD requests")
				return
			}
			var ke *ManifestKeyError
			require.ErrorAs(t, err, &ke)
			assert.Equal(t, tc.wantRefus, ke.UploadID)
			assert.ErrorIs(t, err, ErrManifestDowngrade, "verify says --deep refuses it")
			if tc.wantHeads > 0 {
				assert.Equal(t, tc.wantHeads, f.heads, "HEAD requests")
			}
		})
	}
}

// TestManifestStorageGuard_CheckChainBuildsOnTheWritersKey pins that a sync
// after a key rotation builds on the version sealed under the new key, as its
// writer can (#2300): since #2363 sync's check of the chain judges encrypted
// versions' keys, and the key it stores the dataset under (WriterKeys) is the
// dataset's, for no request. Since the #2363 review round 2, v1, below it
// under the old key, is built on with the old key trusted: a read refuses
// the link without it.
func TestManifestStorageGuard_CheckChainBuildsOnTheWritersKey(t *testing.T) {
	versions := []chainVersion{{id: "v2", encrypted: true, manifest: sealedAt(sealedK2)},
		{id: "v1", encrypted: true, manifest: sealedAt(sealedK1), data: sealedData(sealedK1)}}
	f, chain := buildChain(versions)
	err := NewManifestStorageGuard(f, "b", "p", "v2").Chain(chain).WriterKeys([]string{sealedK2.KMSKeyID}).
		CheckChain(context.Background())
	var ke *ManifestKeyError
	require.ErrorAs(t, err, &ke)
	assert.Equal(t, "v1", ke.UploadID)
	f, chain = buildChain(versions)
	require.NoError(t, NewManifestStorageGuard(f, "b", "p", "v2").Chain(chain).WriterKeys([]string{sealedK2.KMSKeyID}).
		TrustKeys([]string{sealedK1.KMSKeyID}).CheckChain(context.Background()))
	assert.Zero(t, f.heads)
}

// TestManifestStorageGuard_ASealedVersionsFailedHEADIsARefusal pins that a
// HEAD of an encrypted version's data that fails, other than as missing or
// refused, refuses the version, as it does a plaintext one: nothing shows
// that the key it is sealed under is the dataset's. Since the #2404 review's
// round 4, nit a, one that fails as S3 or the network may not fail again, as
// a SlowDown does, leaves it unchecked instead
// (TestManifestStorageGuard_ASampleThatFailsIsJudgedByHowItFailed): a 400,
// as S3 answers a HEAD of an object under SSE-C without its key, is S3's
// answer to the request.
func TestManifestStorageGuard_ASealedVersionsFailedHEADIsARefusal(t *testing.T) {
	f, chain := buildChain([]chainVersion{{id: "v1", encrypted: true, manifest: sealedAt(sealedK2), data: sealedData(sealedK2)}})
	f.headErr = map[string]error{chunkOf("v1"): &smithy.GenericAPIError{Code: "BadRequest", Message: "Bad Request"}}
	g := NewManifestStorageGuard(f, "b", "p", "v1").Chain(chain)
	_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(chunkOf("v1"))})
	require.NoError(t, err)
	var ke *ManifestKeyError
	require.ErrorAs(t, g.Err(), &ke)
	assert.Contains(t, ke.Error(), "couldn't be checked against how the data it reads is stored")
}

// TestCheckManifestKeys pins the check a command that reads a chain's
// manifests but none of its data makes (#2300): each encrypted version that
// builds on an encrypted one is sealed under its key, or noted when trusted.
func TestCheckManifestKeys(t *testing.T) {
	_, rotated := buildChain([]chainVersion{{id: "v3", encrypted: true, manifest: sealedAt(sealedK2)},
		{id: "v2", encrypted: true, manifest: sealedAt(sealedK2)},
		{id: "v1", encrypted: true, manifest: sealedAt(sealedK1)}})
	notes, err := CheckManifestKeys(context.Background(), nil, rotated, nil)
	assert.Empty(t, notes)
	var ke *ManifestKeyError
	require.ErrorAs(t, err, &ke)
	assert.Equal(t, "v2", ke.UploadID)
	assert.Equal(t, "s3://b/"+UploadKey("p", "v2", EncryptedManifestFileNameGZ), ke.Location)
	assert.ErrorIs(t, err, ErrManifestDowngrade)

	// #2415: a change of key is trusted only when both keys are.
	_, err = CheckManifestKeys(context.Background(), nil, rotated, []string{sealedK2.KMSKeyID})
	require.ErrorAs(t, err, &ke)
	assert.Equal(t, "v2", ke.UploadID)
	notes, err = CheckManifestKeys(context.Background(), nil, rotated, []string{sealedK2.KMSKeyID, sealedK1.KMSKeyID})
	require.NoError(t, err)
	require.Len(t, notes, 1)
	assert.Contains(t, notes[0], "trusted on request (--trust-manifest-key "+sealedK1.KMSKeyID+" and "+sealedK2.KMSKeyID+")")

	_, same := buildChain([]chainVersion{{id: "v2", encrypted: true, manifest: sealedAt(sealedK1)},
		{id: "v1", encrypted: true, manifest: sealedAt(sealedK1)}})
	notes, err = CheckManifestKeys(context.Background(), nil, same, nil)
	assert.NoError(t, err)
	assert.Empty(t, notes)
	notes, err = CheckManifestKeys(context.Background(), nil, nil, nil)
	assert.NoError(t, err)
	assert.Empty(t, notes)

	// #2300 review: one opened without learning its key is refused too.
	_, unknown := buildChain([]chainVersion{{id: "v2", encrypted: true, manifest: sealedAt(sealedK1), unsealed: true},
		{id: "v1", encrypted: true, manifest: sealedAt(sealedK1)}})
	_, err = CheckManifestKeys(context.Background(), nil, unknown, []string{sealedK1.KMSKeyID})
	require.ErrorAs(t, err, &ke)
	assert.Equal(t, "v2", ke.UploadID)
	assert.Empty(t, ke.Key)
	assert.Contains(t, err.Error(), "didn't report which key")
}

func TestCheckListedManifestKeys(t *testing.T) {
	src := func(id, key string) ManifestSource {
		return ManifestSource{Bucket: "b", Key: UploadKey("p", id, EncryptedManifestFileNameGZ), Encrypted: key != "", KeyID: key}
	}
	k1, k2 := sealedK1.KMSKeyID, sealedK2.KMSKeyID
	listed := []*Manifest{
		{UploadID: "a2", PreviousManifestID: "a1"}, {UploadID: "a1"},
		{UploadID: "b2", PreviousManifestID: "b1"}, {UploadID: "b1"},
		{UploadID: "c1", PreviousManifestID: "gone"}, nil,
	}
	srcs := map[string]ManifestSource{"a2": src("a2", k1), "a1": src("a1", k1),
		"b2": src("b2", k2), "b1": src("b1", k1), "c1": src("c1", k2)}
	notes, err := CheckListedManifestKeys(context.Background(), nil, listed, srcs, nil)
	assert.Empty(t, notes)
	var ke *ManifestKeyError
	require.ErrorAs(t, err, &ke)
	assert.Equal(t, "b2", ke.UploadID)
	assert.Equal(t, "b1", ke.Parent)
	assert.NotContains(t, err.Error(), "upload a2")

	_, err = CheckListedManifestKeys(context.Background(), nil, listed, srcs, []string{k2})
	require.ErrorAs(t, err, &ke, "#2415: trusted only with both keys")
	notes, err = CheckListedManifestKeys(context.Background(), nil, listed, srcs, []string{k2, k1})
	require.NoError(t, err)
	assert.Len(t, notes, 1)

	notes, err = CheckListedManifestKeys(context.Background(), nil, listed[:2], srcs, nil)
	assert.NoError(t, err)
	assert.Empty(t, notes)
}

// TestManifestStorageGuard_CheckHeadDoesntBlameAnOlderVersionsMissingData pins
// #2300 review item 6: an encrypted version whose own data is there is judged
// as a plaintext one is, so plain verify checked it, and doesn't say no data
// it looked for was found because the version it builds on lost an object.
// That object is still reported missing: a restore would fail on it.
//
// #2569: and the version below, none of whose data is seen, leaves v2
// unchecked whatever is trusted, which plain verify says, with the ways out.
func TestManifestStorageGuard_CheckHeadDoesntBlameAnOlderVersionsMissingData(t *testing.T) {
	f, chain := buildChain([]chainVersion{{id: "v2", encrypted: true, manifest: sealedAt(sealedK1), data: sealedData(sealedK1)},
		{id: "v1", manifest: sealedAt(sealedK1), data: sealedData(sealedK1)}})
	delete(f.objects, chunkOf("v1"))
	g := NewManifestStorageGuard(f, "b", "p", "v2").Chain(chain)
	err := g.CheckHead(context.Background())
	assertUnseenBelow2569(t, err, "v2", "v1")
	assert.NotErrorIs(t, err, ErrDataObjectMissing)
	assert.Equal(t, []string{chunkOf("v1")}, g.Missing())
}

// TestManifestStorageGuard_ReadsOutsideKMSTakeNoRequestWithoutAnEncryptedManifest
// pins that judging objects outside KMS read through an encrypted manifest
// (#2300 review item 2) costs a dataset without one nothing: the guard reads
// nothing more for data that isn't under a KMS key, as before.
func TestManifestStorageGuard_ReadsOutsideKMSTakeNoRequestWithoutAnEncryptedManifest(t *testing.T) {
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	f, chain := buildChain([]chainVersion{{id: "v2", manifest: sealedAt(sses3), data: sealedData(sses3)},
		{id: "v1", manifest: sealedAt(sses3), data: sealedData(sses3)}})
	g := NewManifestStorageGuard(f, "b", "p", "v2").Chain(chain).FailReads()
	for _, k := range []string{chunkOf("v2"), chunkOf("v1")} {
		_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(k)})
		require.NoError(t, err)
	}
	assert.NoError(t, g.Err())
	assert.Zero(t, f.heads, "HEAD requests")
}
