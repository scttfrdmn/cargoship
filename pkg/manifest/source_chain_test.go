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

// chainVersion is one version of a chain in a guard test: what its manifest
// names and how its objects are stored.
type chainVersion struct {
	id        string
	encrypted bool          // its manifest is encrypted
	manifest  storedObject  // how its manifest object is stored
	data      *storedObject // how its own chunk is stored; nil when it names none
	foreign   []string      // other versions' chunks it names (a compacted version)
	extra     map[string]storedObject
	claim     string // the KMS key its manifest records its data under
	// sealed is the KMS key an encrypted manifest's envelope is sealed under,
	// as the read recorded it (ManifestSource.KeyID, #2300): by default the
	// key its manifest object is stored under, as CargoShip stores one, and
	// none when unsealed is set (a read that didn't learn it).
	sealed   string
	unsealed bool
}

// chunkOf is version id's chunk key under prefix p.
func chunkOf(id string) string { return UploadKey("p", id, "shard-0/chunk-0.tar.zst") }

// buildChain stores vs (newest first) in a fake S3 and returns it with the
// ReadChain a read of vs[0] resolves.
func buildChain(vs []chainVersion) (*storageFakeS3, *ReadChain) {
	f := &storageFakeS3{objects: map[string]storedObject{}}
	var ms []*Manifest
	srcs := map[string]ManifestSource{}
	for i, v := range vs {
		m := &Manifest{UploadID: v.id, Prefix: "p"}
		if i+1 < len(vs) {
			m.PreviousManifestID = vs[i+1].id // as ResolveChain resolves it
		}
		if v.claim != "" {
			m.Encryption = &EncryptionMetadata{DataKMSKeyID: v.claim}
		}
		if v.data != nil {
			m.Chunks = append(m.Chunks, ChunkEntry{S3Key: chunkOf(v.id)})
			f.objects[chunkOf(v.id)] = *v.data
		}
		for _, k := range v.foreign {
			m.Chunks = append(m.Chunks, ChunkEntry{S3Key: k})
		}
		name := ManifestFileNameGZ
		if v.encrypted {
			name = EncryptedManifestFileNameGZ
		}
		key := UploadKey("p", v.id, name)
		f.objects[key] = v.manifest
		// Stored: a read dates the manifest it reads (#2397).
		src := ManifestSource{Bucket: "b", Key: key, Encrypted: v.encrypted, Stored: v.manifest.written}
		if v.encrypted && !v.unsealed {
			src.KeyID = v.sealed
			if src.KeyID == "" {
				src.KeyID = v.manifest.enc.KMSKeyID
			}
		}
		srcs[v.id] = src
		for k, o := range v.extra {
			f.objects[k] = o
		}
		ms = append(ms, m)
	}
	return f, NewReadChain("p", ms, srcs)
}

// TestManifestStorageGuard_JudgesEachPlaintextVersionOfTheChain pins #1615:
// the guard judged each data object only against the manifest of the version
// whose root holds it, so a plaintext manifest whose reads all land under
// other versions' roots was never judged. A planted HEAD that names no data
// passed, choosing which of its ancestors' files a read sees. Each plaintext
// version of the chain is now judged against the data it decides, before any
// is served; genuine plaintext chains (a deletion-only version, a key changed
// between syncs, a key added later) still read.
func TestManifestStorageGuard_JudgesEachPlaintextVersionOfTheChain(t *testing.T) {
	k1 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/one"}
	k2 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/two"}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	recent := kmsManifestsSince.Add(time.Hour)
	old := kmsManifestsSince.Add(-30 * 24 * time.Hour)
	at := func(e ObjectEncryption, when time.Time) storedObject { return storedObject{e, when} }
	data := func(e ObjectEncryption) *storedObject { o := at(e, recent); return &o }

	tests := []struct {
		name      string
		chain     []chainVersion
		noChain   bool // the guard isn't given the chain
		read      []string
		trust     bool
		wantRefus string // the version refused, "" for none
		wantNote  string
	}{
		{name: "a planted HEAD that names no data, over an encrypted version",
			chain: []chainVersion{{id: "v2", manifest: at(sses3, recent)},
				{id: "v1", encrypted: true, manifest: at(k1, recent), data: data(k1)}},
			read: []string{chunkOf("v1")}, wantRefus: "v2"},
		{name: "trusted on request",
			chain: []chainVersion{{id: "v2", manifest: at(sses3, recent)},
				{id: "v1", encrypted: true, manifest: at(k1, recent), data: data(k1)}},
			read: []string{chunkOf("v1")}, trust: true, wantNote: "trusted on request"},
		{name: "a HEAD that names no data written before v0.44.0 is noted",
			chain: []chainVersion{{id: "v2", manifest: at(sses3, old)},
				{id: "v1", encrypted: true, manifest: at(k1, recent), data: data(k1)}},
			read: []string{chunkOf("v1")}, wantNote: "before v0.44.0"},
		{name: "a deletion-only HEAD stored under the data key",
			chain: []chainVersion{{id: "v2", manifest: at(k1, recent)},
				{id: "v1", manifest: at(k1, recent), data: data(k1)}},
			read: []string{chunkOf("v1")}},
		// #2194: a deletion-only sync after a key rotation stores its
		// manifest under the new key, which it records, and names no data.
		{name: "a deletion-only HEAD after a key change",
			chain: []chainVersion{{id: "v2", manifest: at(k2, recent), claim: k2.KMSKeyID},
				{id: "v1", manifest: at(k1, recent), data: data(k1), claim: k1.KMSKeyID}},
			read: []string{chunkOf("v1")}},
		{name: "a deletion-only version after a key change, under a newer one",
			chain: []chainVersion{{id: "v3", manifest: at(k2, recent), data: data(k2), claim: k2.KMSKeyID},
				{id: "v2", manifest: at(k2, recent), claim: k2.KMSKeyID},
				{id: "v1", manifest: at(k1, recent), data: data(k1), claim: k1.KMSKeyID}},
			read: []string{chunkOf("v3"), chunkOf("v1")}},
		{name: "a planted HEAD that names no data, records a key and isn't under one",
			chain: []chainVersion{{id: "v2", manifest: at(sses3, recent), claim: k2.KMSKeyID},
				{id: "v1", manifest: at(k1, recent), data: data(k1), claim: k1.KMSKeyID}},
			read: []string{chunkOf("v1")}, wantRefus: "v2"},
		{name: "a planted HEAD that names no data, under another key, records none",
			chain: []chainVersion{{id: "v2", manifest: at(k2, recent)},
				{id: "v1", encrypted: true, manifest: at(k1, recent), data: data(k1)}},
			read: []string{chunkOf("v1")}, wantRefus: "v2"},
		{name: "a planted HEAD that names only a pruned version's objects, under another key",
			chain: []chainVersion{{id: "v2", manifest: at(k2, recent), claim: k2.KMSKeyID, foreign: []string{chunkOf("v1")},
				extra: map[string]storedObject{chunkOf("v1"): at(k1, recent)}}},
			read: []string{chunkOf("v1")}, wantRefus: "v2"},
		{name: "a planted HEAD whose own data isn't under a KMS key",
			chain: []chainVersion{{id: "v2", manifest: at(sses3, recent), data: data(sses3)},
				{id: "v1", encrypted: true, manifest: at(k1, recent), data: data(k1)}},
			read: []string{chunkOf("v2"), chunkOf("v1")}, wantRefus: "v2"},
		{name: "a planted HEAD that names its own data, not stored under its key",
			chain: []chainVersion{{id: "v2", manifest: at(sses3, recent), data: data(k1)},
				{id: "v1", encrypted: true, manifest: at(k1, recent), data: data(k1)}},
			read: []string{chunkOf("v1")}, wantRefus: "v2"},
		{name: "the key changed between versions",
			chain: []chainVersion{{id: "v2", manifest: at(k2, recent), data: data(k2)},
				{id: "v1", manifest: at(k1, recent), data: data(k1)}},
			read: []string{chunkOf("v1"), chunkOf("v2")}},
		{name: "a key added after the first version",
			chain: []chainVersion{{id: "v2", manifest: at(k1, recent), data: data(k1)},
				{id: "v1", manifest: at(sses3, recent), data: data(sses3)}},
			read: []string{chunkOf("v2"), chunkOf("v1")}},
		{name: "a planted ancestor that names no data, whose older data isn't read",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: at(k1, recent), data: data(k1)},
				{id: "v2", manifest: at(sses3, recent)},
				{id: "v1", encrypted: true, manifest: at(k1, recent), data: data(k1)}},
			read: []string{chunkOf("v3")}, wantRefus: "v2"},
		{name: "a planted HEAD that names another upload's chunk",
			chain: []chainVersion{{id: "x", manifest: at(sses3, recent), foreign: []string{chunkOf("z")},
				extra: map[string]storedObject{chunkOf("z"): at(k1, recent),
					UploadKey("p", "z", EncryptedManifestFileNameGZ): at(k1, recent)}}},
			read: []string{chunkOf("z")}, wantRefus: "x"},
		{name: "the same, read at the chunk's legacy location",
			chain: []chainVersion{{id: "x", manifest: at(sses3, recent), foreign: []string{chunkOf("z")},
				extra: map[string]storedObject{"p//uploads/z/shard-0/chunk-0.tar.zst": at(k1, recent),
					UploadKey("p", "z", EncryptedManifestFileNameGZ): at(k1, recent)}}},
			read: []string{"p//uploads/z/shard-0/chunk-0.tar.zst"}, wantRefus: "x"},
		{name: "without the chain, the upload read is judged against all it reads",
			chain: []chainVersion{{id: "v2", manifest: at(k2, recent), data: data(k2)},
				{id: "v1", manifest: at(k1, recent), data: data(k1)}},
			noChain: true, read: []string{chunkOf("v1")}, wantRefus: "v2"},

		// #1618: a version compacted by prune names its former ancestors'
		// objects, and their manifests are gone.
		{name: "a compacted version after a key change",
			chain: []chainVersion{{id: "v2", manifest: at(k2, recent), data: data(k2), foreign: []string{chunkOf("v1")},
				extra: map[string]storedObject{chunkOf("v1"): at(k1, recent)}}},
			read: []string{chunkOf("v1"), chunkOf("v2")}},
		// #2300: an encrypted version's objects must be under the key it is
		// sealed under; one that names them under another key is refused
		// (TestManifestStorageGuard_JudgesEncryptedVersionsByTheirKey).
		{name: "a version with an encrypted manifest that names another version's objects under its key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2, recent), data: data(k2),
				foreign: []string{chunkOf("v1")}, extra: map[string]storedObject{chunkOf("v1"): at(k2, recent)}}},
			read: []string{chunkOf("v1")}},
		{name: "a compaction whose prune didn't delete the absorbed version",
			chain: []chainVersion{{id: "v2", manifest: at(k2, recent), data: data(k2), foreign: []string{chunkOf("v1")},
				extra: map[string]storedObject{chunkOf("v1"): at(k1, recent),
					UploadKey("p", "v1", ManifestFileNameGZ): at(k1, recent)}}},
			read: []string{chunkOf("v1"), chunkOf("v2")}},
		{name: "a compacted version under a newer one",
			chain: []chainVersion{{id: "v3", manifest: at(k2, recent), data: data(k2)},
				{id: "v2", manifest: at(k2, recent), data: data(k2), foreign: []string{chunkOf("v1")},
					extra: map[string]storedObject{chunkOf("v1"): at(k1, recent)}}},
			read: []string{chunkOf("v1"), chunkOf("v3")}},
		{name: "a planted manifest that names a pruned version's objects and none of its own",
			chain: []chainVersion{{id: "v2", manifest: at(sses3, recent), foreign: []string{chunkOf("v1")},
				extra: map[string]storedObject{chunkOf("v1"): at(k1, recent)}}},
			read: []string{chunkOf("v1")}, wantRefus: "v2"},
		{name: "a planted manifest whose own data isn't under a KMS key",
			chain: []chainVersion{{id: "v2", manifest: at(sses3, recent), data: data(sses3), foreign: []string{chunkOf("v1")},
				extra: map[string]storedObject{chunkOf("v1"): at(k1, recent)}}},
			read: []string{chunkOf("v1")}, wantRefus: "v2"},
		{name: "a planted manifest over a compacted version's own data",
			chain: []chainVersion{{id: "v2", manifest: at(sses3, recent), data: data(k2), foreign: []string{chunkOf("v1")},
				extra: map[string]storedObject{chunkOf("v1"): at(k1, recent)}}},
			read: []string{chunkOf("v1")}, wantRefus: "v2"},
		{name: "a planted manifest stored under another key than its own data",
			chain: []chainVersion{{id: "v2", manifest: at(k1, recent), data: data(k2), foreign: []string{chunkOf("v1")},
				extra: map[string]storedObject{chunkOf("v1"): at(k1, recent)}}},
			read: []string{chunkOf("v1")}, wantRefus: "v2"},
		{name: "a compacted version trusted on request doesn't vouch, but is trusted",
			chain: []chainVersion{{id: "v2", manifest: at(sses3, recent), data: data(k2), foreign: []string{chunkOf("v1")},
				extra: map[string]storedObject{chunkOf("v1"): at(k1, recent)}}},
			read: []string{chunkOf("v1")}, trust: true, wantNote: "trusted on request"},
		{name: "a planted ancestor that names a pruned version's objects, under a genuine HEAD",
			chain: []chainVersion{{id: "v3", manifest: at(k2, recent), data: data(k2)},
				{id: "v2", manifest: at(sses3, recent), foreign: []string{chunkOf("v1")},
					extra: map[string]storedObject{chunkOf("v1"): at(k1, recent)}}},
			read: []string{chunkOf("v1")}, wantRefus: "v2"},
		{name: "without the chain, a pruned version's objects are judged against the upload read",
			chain: []chainVersion{{id: "v2", manifest: at(k2, recent), data: data(k2), foreign: []string{chunkOf("v1")},
				extra: map[string]storedObject{chunkOf("v1"): at(k1, recent)}}},
			noChain: true, read: []string{chunkOf("v1")}, wantRefus: "v2"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, failReads := range []bool{false, true} {
				f, chain := buildChain(tc.chain)
				g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Trust(tc.trust)
				if !tc.noChain {
					g.Chain(chain)
				}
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
				var ue *UnauthenticatedManifestError
				require.ErrorAs(t, g.Err(), &ue)
				assert.Equal(t, tc.wantRefus, ue.UploadID)
				assert.ErrorIs(t, g.Err(), ErrManifestDowngrade)
				if failReads {
					assert.ErrorIs(t, readErr, ErrManifestDowngrade, "a read through a refused chain fails")
				} else {
					assert.NoError(t, readErr, "without FailReads the read goes ahead")
				}
			}
		})
	}
}

// TestManifestStorageGuard_ChainHEADBudget pins what judging the chain costs
// (#1615): for a plaintext version a HEAD of one data object and one of its
// manifest, however many objects are read. For a chain whose manifests are
// all encrypted it was nothing; since #2300 it is one HEAD of the oldest
// version's data, whose key it is sealed under, and nothing for each version
// that builds on a version sealed under its key.
func TestManifestStorageGuard_ChainHEADBudget(t *testing.T) {
	k := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "k"}
	recent := kmsManifestsSince.Add(time.Hour)
	data := &storedObject{k, recent}
	for _, tc := range []struct {
		name      string
		encrypted bool
		wantHeads int
	}{
		{name: "encrypted manifests", encrypted: true, wantHeads: 1},
		{name: "plaintext manifests", wantHeads: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, chain := buildChain([]chainVersion{
				{id: "v2", encrypted: tc.encrypted, manifest: storedObject{k, recent}, data: data},
				{id: "v1", encrypted: tc.encrypted, manifest: storedObject{k, recent}, data: data},
			})
			g := NewManifestStorageGuard(f, "b", "p", "v2").Chain(chain).FailReads()
			for range 3 {
				for _, id := range []string{"v1", "v2"} {
					_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Key: aws.String(chunkOf(id))})
					require.NoError(t, err)
				}
			}
			require.NoError(t, g.Err())
			assert.Equal(t, tc.wantHeads, f.heads, "HEAD requests")
		})
	}
}

// TestManifestStorageGuard_CheckHeadOfAHeadWithNoDataOfItsOwn pins #1615 for
// plain verify: the HEAD named no data, so verify had no object to HEAD and
// said nothing. It is judged against the nearest older version's data, for
// two HEADs, as one that names its own data is.
func TestManifestStorageGuard_CheckHeadOfAHeadWithNoDataOfItsOwn(t *testing.T) {
	k := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "k"}
	recent := kmsManifestsSince.Add(time.Hour)
	f, chain := buildChain([]chainVersion{
		{id: "v3", manifest: storedObject{ObjectEncryption{Algorithm: "AES256"}, recent}},
		{id: "v2", encrypted: true, manifest: storedObject{k, recent}},
		{id: "v1", encrypted: true, manifest: storedObject{k, recent}, data: &storedObject{k, recent}},
	})
	g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(chain)
	err := g.CheckHead(context.Background())
	var ue *UnauthenticatedManifestError
	require.ErrorAs(t, err, &ue)
	assert.Equal(t, "v3", ue.UploadID)
	assert.Equal(t, "v1", ue.DataUploadID)
	assert.Contains(t, err.Error(), "upload v3's manifest reads data stored with SSE-KMS under k")
	assert.Equal(t, 2, f.heads, "HEAD requests")
}

// TestManifestStorageGuard_IgnoresAChainOfAnotherUpload pins that Chain takes
// only the chain of the upload the guard reads: another one would judge the
// wrong manifests, so the guard judges as it does without one.
func TestManifestStorageGuard_IgnoresAChainOfAnotherUpload(t *testing.T) {
	_, chain := buildChain([]chainVersion{{id: "other"}})
	g := NewManifestStorageGuard(&storageFakeS3{}, "b", "p", "v1").Chain(chain)
	assert.Nil(t, g.chain)
	_, chain = buildChain([]chainVersion{{id: "v1"}})
	g = NewManifestStorageGuard(&storageFakeS3{}, "b", "q", "v1").Chain(chain)
	assert.Nil(t, g.chain, "a chain built under another prefix")
	assert.Error(t, g.CheckHead(context.Background()), "CheckHead without a chain can't check")
}
