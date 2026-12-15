package manifest

import (
	"context"
	"testing"
	"time"

	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_CheckChain pins the check sync makes of the chain
// it builds on (#1629): sync read it without the guard, so it built versions
// on a chain every read refuses. CheckChain judges the chain as a read of all
// of it would, without reading data. A writer S3 won't let HEAD its data (a
// write-only fleet writer) judges each plaintext manifest by the key it
// records its data under instead.
func TestManifestStorageGuard_CheckChain(t *testing.T) {
	k1 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/one"}
	k2 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/two"}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	recent := kmsManifestsSince.Add(time.Hour)
	old := kmsManifestsSince.Add(-30 * 24 * time.Hour)
	at := func(e ObjectEncryption, when time.Time) storedObject { return storedObject{e, when} }
	data := func(e ObjectEncryption) *storedObject { o := at(e, recent); return &o }
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	throttled := &smithy.GenericAPIError{Code: "SlowDown", Message: "Please reduce your request rate"}
	dataOf := func(ids ...string) map[string]error {
		errs := map[string]error{}
		for _, id := range ids {
			errs[chunkOf(id)] = denied
		}
		return errs
	}

	tests := []struct {
		name       string
		chain      []chainVersion
		headErr    map[string]error
		trust      bool
		wantRefus  string // the version refused, "" for none
		wantClaim  bool   // refused by the key it records
		wantUnchkd bool   // ErrManifestUnchecked, not a refusal
		wantNote   string
		wantHeads  int // -1: don't check
	}{
		{name: "a genuine plaintext chain",
			chain: []chainVersion{{id: "v2", manifest: at(k1, recent), data: data(k1)},
				{id: "v1", manifest: at(k1, recent), data: data(k1)}},
			wantHeads: 4},
		// #2363: judged by its key, as a read judges it: v2 by v1's, for
		// no request, and v1 by its own data.
		{name: "an encrypted chain takes a HEAD of its first version's data",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1, recent), data: data(k1)},
				{id: "v1", encrypted: true, manifest: at(k1, recent), data: data(k1)}},
			wantHeads: 1},
		{name: "a plaintext manifest put back without the key",
			chain:     []chainVersion{{id: "v1", manifest: at(sses3, recent), data: data(k1)}},
			wantRefus: "v1", wantHeads: 2},
		{name: "a planted HEAD that names no data, over an encrypted version",
			chain: []chainVersion{{id: "v2", manifest: at(sses3, recent)},
				{id: "v1", encrypted: true, manifest: at(k1, recent), data: data(k1)}},
			wantRefus: "v2", wantHeads: -1},
		{name: "a planted HEAD that names another upload's chunk",
			chain: []chainVersion{{id: "x", manifest: at(sses3, recent), foreign: []string{chunkOf("z")},
				extra: map[string]storedObject{chunkOf("z"): at(k1, recent),
					UploadKey("p", "z", EncryptedManifestFileNameGZ): at(k1, recent)}}},
			wantRefus: "x", wantHeads: -1},
		{name: "a compacted version after a key change",
			chain: []chainVersion{{id: "v2", manifest: at(k2, recent), data: data(k2), foreign: []string{chunkOf("v1")},
				extra: map[string]storedObject{chunkOf("v1"): at(k1, recent)}}},
			wantHeads: 2},
		{name: "a key changed between versions",
			chain: []chainVersion{{id: "v2", manifest: at(k2, recent), data: data(k2)},
				{id: "v1", manifest: at(k1, recent), data: data(k1)}},
			wantHeads: 4},
		{name: "trusted on request",
			chain: []chainVersion{{id: "v1", manifest: at(sses3, recent), data: data(k1)}},
			trust: true, wantNote: "trusted on request", wantHeads: -1},
		// #2194: the next sync of a dataset whose HEAD is a deletion-only
		// version written after a key rotation. It names no data, so its
		// manifest is judged as stored, one HEAD.
		{name: "a deletion-only HEAD after a key change",
			chain: []chainVersion{{id: "v2", manifest: at(k2, recent), claim: k2.KMSKeyID},
				{id: "v1", manifest: at(k1, recent), data: data(k1), claim: k1.KMSKeyID}},
			wantHeads: 3},
		{name: "a planted HEAD that names no data, records a key and isn't under one",
			chain: []chainVersion{{id: "v2", manifest: at(sses3, recent), claim: k2.KMSKeyID},
				{id: "v1", manifest: at(k1, recent), data: data(k1), claim: k1.KMSKeyID}},
			wantRefus: "v2", wantHeads: -1},

		// A write-only writer: S3 denies a HEAD of its data. Each version's
		// data takes 2 HEADs, its key and its legacy one (#1105), and the
		// first denial ends the search; a manifest takes 1.
		{name: "write-only: a manifest stored under a KMS key",
			chain: []chainVersion{{id: "v2", manifest: at(k1, recent), data: data(k1), claim: k1.KMSKeyID},
				{id: "v1", manifest: at(k1, recent), data: data(k1), claim: k1.KMSKeyID}},
			headErr: dataOf("v1", "v2"), wantHeads: 6},
		{name: "write-only: a manifest put back without the key",
			chain:   []chainVersion{{id: "v1", manifest: at(sses3, recent), data: data(k1), claim: k1.KMSKeyID}},
			headErr: dataOf("v1"), wantRefus: "v1", wantClaim: true, wantHeads: 3},
		{name: "write-only: an ancestor put back without the key",
			chain: []chainVersion{{id: "v2", manifest: at(k1, recent), data: data(k1), claim: k1.KMSKeyID},
				{id: "v1", manifest: at(sses3, recent), data: data(k1), claim: k1.KMSKeyID}},
			headErr: dataOf("v1", "v2"), wantRefus: "v1", wantClaim: true, wantHeads: -1},
		{name: "write-only: a manifest that records no KMS key",
			chain:   []chainVersion{{id: "v1", manifest: at(sses3, recent), data: data(sses3)}},
			headErr: dataOf("v1"), wantHeads: 2},
		{name: "write-only: one written before v0.44.0 is noted",
			chain:   []chainVersion{{id: "v1", manifest: at(sses3, old), data: data(k1), claim: k1.KMSKeyID}},
			headErr: dataOf("v1"), wantNote: "before v0.44.0", wantHeads: 3},
		{name: "write-only: trusted on request",
			chain:   []chainVersion{{id: "v1", manifest: at(sses3, recent), data: data(k1), claim: k1.KMSKeyID}},
			headErr: dataOf("v1"), trust: true, wantNote: "trusted on request", wantHeads: 3},

		// A failure that isn't a denial leaves the manifest unchecked.
		{name: "a HEAD of the data throttled",
			chain:   []chainVersion{{id: "v1", manifest: at(sses3, recent), data: data(k1)}},
			headErr: map[string]error{chunkOf("v1"): throttled}, wantUnchkd: true, wantHeads: -1},
		{name: "a HEAD of the manifest throttled",
			chain:   []chainVersion{{id: "v1", manifest: at(k1, recent), data: data(k1)}},
			headErr: map[string]error{UploadKey("p", "v1", ManifestFileNameGZ): throttled}, wantUnchkd: true, wantHeads: -1},
		{name: "write-only: a HEAD of the manifest throttled",
			chain:      []chainVersion{{id: "v1", manifest: at(sses3, recent), data: data(k1), claim: k1.KMSKeyID}},
			headErr:    map[string]error{chunkOf("v1"): denied, UploadKey("p", "v1", ManifestFileNameGZ): throttled},
			wantUnchkd: true, wantHeads: -1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, chain := buildChain(tc.chain)
			f.headErr = tc.headErr
			g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(chain).Trust(tc.trust)
			err := g.CheckChain(context.Background())
			if tc.wantHeads >= 0 {
				assert.Equal(t, tc.wantHeads, f.heads, "HEAD requests")
			}
			switch {
			case tc.wantUnchkd:
				require.ErrorIs(t, err, ErrManifestUnchecked)
				assert.NotErrorIs(t, err, ErrManifestDowngrade, "a check that couldn't be made isn't a refusal")
			case tc.wantRefus != "":
				var ue *UnauthenticatedManifestError
				require.ErrorAs(t, err, &ue)
				assert.Equal(t, tc.wantRefus, ue.UploadID)
				assert.Equal(t, tc.wantClaim, ue.Claimed)
				assert.ErrorIs(t, err, ErrManifestDowngrade)
				if tc.wantClaim {
					assert.Contains(t, err.Error(), "records its data stored with SSE-KMS under "+k1.KMSKeyID)
				}
			default:
				require.NoError(t, err)
				if tc.wantNote == "" {
					assert.Empty(t, g.Notes())
				} else {
					require.NotEmpty(t, g.Notes())
					assert.Contains(t, g.Notes()[0], tc.wantNote)
				}
			}
		})
	}
}

// TestManifestStorageGuard_CheckChainWithoutAChain pins that CheckChain can't
// check what it wasn't given.
func TestManifestStorageGuard_CheckChainWithoutAChain(t *testing.T) {
	err := NewManifestStorageGuard(&storageFakeS3{}, "b", "p", "v1").CheckChain(context.Background())
	assert.ErrorIs(t, err, ErrManifestUnchecked)
}

// TestCheckWrittenManifest pins the check a fleet writer makes of the version
// its manifest cache builds on (#1629): the cache records the version as the
// writer wrote it, so a manifest no longer stored that way is refused.
func TestCheckWrittenManifest(t *testing.T) {
	k := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/one"}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	recent := kmsManifestsSince.Add(time.Hour)
	old := kmsManifestsSince.Add(-30 * 24 * time.Hour)
	plain, sealed := UploadKey("p", "v1", ManifestFileNameGZ), UploadKey("p", "v1", EncryptedManifestFileNameGZ)
	encrypted := &EncryptionMetadata{ManifestEncrypted: true, DataKMSKeyID: k.KMSKeyID}
	kmsData := &EncryptionMetadata{DataKMSKeyID: k.KMSKeyID}

	tests := []struct {
		name       string
		written    *EncryptionMetadata
		stored     map[string]storedObject
		headErr    error
		wantRefus  bool
		wantUnchkd bool
	}{
		{name: "written without encryption", stored: map[string]storedObject{plain: {sses3, recent}}},
		{name: "an encrypted manifest still there", written: encrypted,
			stored: map[string]storedObject{sealed: {k, recent}}},
		{name: "an encrypted manifest with a plaintext one beside it", written: encrypted,
			stored: map[string]storedObject{sealed: {k, recent}, plain: {sses3, recent}}},
		{name: "an encrypted manifest replaced by a plaintext one", written: encrypted,
			stored: map[string]storedObject{plain: {k, recent}}, wantRefus: true},
		{name: "a plaintext manifest under a KMS key", written: kmsData,
			stored: map[string]storedObject{plain: {k, recent}}},
		{name: "a plaintext manifest put back without the key", written: kmsData,
			stored: map[string]storedObject{plain: {sses3, recent}}, wantRefus: true},
		{name: "one written before v0.44.0", written: kmsData,
			stored: map[string]storedObject{plain: {sses3, old}}},
		{name: "a HEAD S3 denies", written: kmsData,
			stored:  map[string]storedObject{plain: {sses3, recent}},
			headErr: &smithy.GenericAPIError{Code: "AccessDenied"}},
		{name: "a HEAD throttled", written: kmsData,
			stored:  map[string]storedObject{plain: {sses3, recent}},
			headErr: &smithy.GenericAPIError{Code: "SlowDown"}, wantUnchkd: true},
		{name: "no plaintext manifest listed", written: kmsData, stored: map[string]storedObject{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := &storageFakeS3{objects: tc.stored, headErr: map[string]error{plain: tc.headErr}}
			var keys []string
			for key := range tc.stored {
				keys = append(keys, key, "p/uploads/v1/files/a.txt")
			}
			err := CheckWrittenManifest(context.Background(), f, "b", &Manifest{UploadID: "v1", Encryption: tc.written}, keys)
			switch {
			case tc.wantRefus:
				assert.ErrorIs(t, err, ErrManifestDowngrade)
			case tc.wantUnchkd:
				assert.ErrorIs(t, err, ErrManifestUnchecked)
				assert.NotErrorIs(t, err, ErrManifestDowngrade)
			default:
				assert.NoError(t, err)
			}
		})
	}
}

// TestLocateManifest pins where LocateManifest finds a manifest a lister
// read: as a read of its form finds it.
func TestLocateManifest(t *testing.T) {
	k := storedObject{ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "k"}, time.Now()}
	for _, tc := range []struct {
		name      string
		objects   []string
		encrypted bool
		headErr   map[string]error
		want      string
	}{
		{name: "plaintext", objects: []string{UploadKey("p", "v1", ManifestFileNameGZ)},
			want: UploadKey("p", "v1", ManifestFileNameGZ)},
		{name: "plaintext, uncompressed", objects: []string{UploadKey("p", "v1", ManifestFileName)},
			want: UploadKey("p", "v1", ManifestFileName)},
		{name: "plaintext, at the legacy location", objects: []string{"p//uploads/v1/" + ManifestFileNameGZ},
			want: "p//uploads/v1/" + ManifestFileNameGZ},
		{name: "encrypted, beside a plaintext one", encrypted: true,
			objects: []string{UploadKey("p", "v1", ManifestFileNameGZ), UploadKey("p", "v1", EncryptedManifestFileNameGZ)},
			want:    UploadKey("p", "v1", EncryptedManifestFileNameGZ)},
		{name: "none", objects: nil},
		{name: "a HEAD that fails", objects: []string{UploadKey("p", "v1", ManifestFileName)},
			headErr: map[string]error{UploadKey("p", "v1", ManifestFileNameGZ): &smithy.GenericAPIError{Code: "SlowDown"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &storageFakeS3{objects: map[string]storedObject{}, headErr: tc.headErr}
			for _, o := range tc.objects {
				f.objects[o] = k
			}
			src, err := LocateManifest(context.Background(), f, "b", "p", "v1", tc.encrypted)
			if tc.want == "" {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, ManifestSource{Bucket: "b", Key: tc.want, Encrypted: tc.encrypted}, src)
		})
	}
}
