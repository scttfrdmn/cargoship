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

// TestManifestStorageGuard_FindsDataWhereAReadDoes pins #1665: the guard
// sampled a version's data at the key ResolveObjectKeyAt names, and its
// pre-#1012 twin, while a read finds it at every key ObjectKeys names.
//   - A chunk an earlier balance stored at its PriorObjectKey was "not there",
//     so plain verify said "Manifest storage: not checked", and the manifest
//     was never judged against it.
//   - A direct upload's file before v0.31.0, at its full key under the prefix
//     "uploads", resolved into another upload's root, so the guard sampled
//     nothing of the version's own and passed it unjudged.
func TestManifestStorageGuard_FindsDataWhereAReadDoes(t *testing.T) {
	const (
		prefix = "uploads"
		id     = "20261205-1665"
	)
	kms := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/data"}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	recent := kmsManifestsSince.Add(72 * time.Hour)
	plain := UploadKey(prefix, id, ManifestFileNameGZ)

	tests := []struct {
		name  string
		m     *Manifest
		at    string // where the data object is
		heads int    // HEADs of data objects until it is found, then of the manifest
	}{
		{"a rebalanced chunk at its prior key",
			&Manifest{UploadID: id, Prefix: prefix, Version: "2.3",
				Chunks: []ChunkEntry{{S3Key: "uploads/" + id + "/shard-0/chunk-rebalance-0.tar.zst"}}},
			"uploads/" + id + "/shard-0/chunk-rebalance-0.tar.zst", 4}, // its key, its legacy twin, its prior key
		{"a direct upload's file before v0.31.0 at its full key",
			&Manifest{UploadID: id, Prefix: prefix, Version: "2.1",
				Files: []FileEntry{{Path: "x1/shard-0/chunk-a.txt", S3Key: "uploads/x1/shard-0/chunk-a.txt"}}},
			"uploads/x1/shard-0/chunk-a.txt", 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			recorded := namedObjectKeys(tc.m)[0]
			require.Equal(t, tc.at, firstHolding(NewObjectKeys(tc.m, prefix), recorded, tc.at),
				"the test's object must be where a read finds it")

			chain := NewReadChain(prefix, []*Manifest{tc.m}, map[string]ManifestSource{id: {Bucket: "b", Key: plain}})

			f := &storageFakeS3{objects: map[string]storedObject{tc.at: {kms, recent}, plain: {kms, recent}}}
			g := NewManifestStorageGuard(f, "b", prefix, id).Chain(chain)
			require.NoError(t, g.CheckHead(context.Background()), "the guard must find the data object where a read does")
			require.NoError(t, g.Err())
			assert.Empty(t, g.Notes())
			assert.Equal(t, tc.heads, f.heads, "the data object, then the manifest object: the manifest was judged against it")

			f = &storageFakeS3{objects: map[string]storedObject{tc.at: {kms, recent}, plain: {sses3, recent}}}
			g = NewManifestStorageGuard(f, "b", prefix, id).Chain(chain)
			assert.ErrorIs(t, g.CheckHead(context.Background()), ErrManifestDowngrade,
				"a manifest not stored under its data's key is refused, wherever a read finds the data")
		})
	}
}

// firstHolding returns which of the key s3Key resolves to and its alternates
// is at, or "".
func firstHolding(keys *ObjectKeys, s3Key, at string) string {
	key := keys.Key(s3Key)
	for _, k := range append([]string{key}, keys.Alternates(key)...) {
		if k == at {
			return k
		}
	}
	return ""
}

// TestManifestStorageGuard_JudgesAPriorKeyAsItsVersion pins the other half of
// #1665: versionOf, namersOf and deferredOf took a data object read at its
// PriorObjectKey for one under no upload's root, the upload read's. Under the
// prefix "uploads", the prior key of v1's "uploads/uploads/v1/…" is
// "uploads/v1/…", so a KMS object of v1 was judged against v2's encrypted
// manifest, and a planted plaintext manifest of v1 (or of the compacted
// version that names v1's object) was never judged against it (#1618).
func TestManifestStorageGuard_JudgesAPriorKeyAsItsVersion(t *testing.T) {
	const prefix = "uploads"
	kms := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/data"}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	recent := kmsManifestsSince.Add(72 * time.Hour)
	rel := "uploads/v1/shard-0/chunk-rebalance-0.tar.zst" // the key balance records
	prior := "uploads/v1/shard-0/chunk-rebalance-0.tar.zst"
	enc := func(id string) string { return UploadKey(prefix, id, EncryptedManifestFileNameGZ) }
	plain := func(id string) string { return UploadKey(prefix, id, ManifestFileNameGZ) }
	ctx := context.Background()

	t.Run("its own version's manifest", func(t *testing.T) {
		v2 := &Manifest{UploadID: "v2", Prefix: prefix, Version: "2.3", PreviousManifestID: "v1",
			Chunks: []ChunkEntry{{S3Key: "uploads/v2/shard-0/chunk-0.tar.zst"}}}
		v1 := &Manifest{UploadID: "v1", Prefix: prefix, Version: "2.3", Chunks: []ChunkEntry{{S3Key: rel}}}
		f := &storageFakeS3{objects: map[string]storedObject{
			enc("v2"): {kms, recent},
			NewObjectKeys(v2, prefix).Key(v2.Chunks[0].S3Key): {kms, recent},
			plain("v1"): {sses3, recent}, // planted: not under the data key
			prior:       {kms, recent},
		}}
		chain := NewReadChain(prefix, []*Manifest{v2, v1}, map[string]ManifestSource{
			"v2": {Bucket: "b", Key: enc("v2"), Encrypted: true}, "v1": {Bucket: "b", Key: plain("v1")}})
		g := NewManifestStorageGuard(f, "b", prefix, "v2").Chain(chain)
		_, err := g.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(prior)})
		require.NoError(t, err)
		var ue *UnauthenticatedManifestError
		require.ErrorAs(t, g.Err(), &ue, "v1's plaintext manifest decides what is read of its object at its prior key")
		assert.Equal(t, "v1", ue.UploadID)
		assert.Equal(t, "v1", ue.DataUploadID, "the object at the prior key is v1's")
	})

	t.Run("the compacted version that names it", func(t *testing.T) {
		// v3 is read; v2, compacted, names v1's object; prune deleted v1.
		v3 := &Manifest{UploadID: "v3", Prefix: prefix, Version: "2.3", PreviousManifestID: "v2"}
		v2 := &Manifest{UploadID: "v2", Prefix: prefix, Version: "2.3", Chunks: []ChunkEntry{{S3Key: rel}}}
		f := &storageFakeS3{objects: map[string]storedObject{
			enc("v3"):   {kms, recent},
			plain("v2"): {sses3, recent}, // planted
			prior:       {kms, recent},
		}}
		chain := NewReadChain(prefix, []*Manifest{v3, v2}, map[string]ManifestSource{
			"v3": {Bucket: "b", Key: enc("v3"), Encrypted: true}, "v2": {Bucket: "b", Key: plain("v2")}})
		g := NewManifestStorageGuard(f, "b", prefix, "v3").Chain(chain)
		_, err := g.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(prior)})
		require.NoError(t, err)
		var ue *UnauthenticatedManifestError
		require.ErrorAs(t, g.Err(), &ue, "v2 names v1's object, so its plaintext manifest is judged against it")
		assert.Equal(t, "v2", ue.UploadID)

		g = NewManifestStorageGuard(f, "b", prefix, "v3").Chain(chain)
		require.ErrorIs(t, g.CheckChain(ctx), ErrManifestDowngrade, "sync's check finds the object v2 names where a read does")
	})
}
