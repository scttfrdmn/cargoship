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

// compactedPlant2495 is #2495's layout: v1 was pruned, so its manifest is
// gone, but its object chunkOf("v1") is stored as orphan, dated orphanOn.
// v2, plaintext and compacted (its manifest dated v2On), names that object
// and, when own, one of its own, stored the same way. v3, encrypted under
// sealedK1, builds on v2.
func compactedPlant2495(orphan storedObject, v2On time.Time, own bool) (*storageFakeS3, *ReadChain) {
	f := &storageFakeS3{objects: map[string]storedObject{
		chunkOf("v1"):                            orphan,
		chunkOf("v3"):                            sealedAt(sealedK1),
		UploadKey("p", "v2", ManifestFileNameGZ): {orphan.enc, v2On},
		UploadKey("p", "v3", EncryptedManifestFileNameGZ): sealedAt(sealedK1),
	}}
	chunks := []ChunkEntry{{S3Key: chunkOf("v1")}}
	if own {
		f.objects[chunkOf("v2")] = orphan
		chunks = append(chunks, ChunkEntry{S3Key: chunkOf("v2")})
	}
	v3 := &Manifest{UploadID: "v3", Prefix: "p", PreviousManifestID: "v2",
		Encryption: &EncryptionMetadata{DataKMSKeyID: sealedK1.KMSKeyID}, Chunks: []ChunkEntry{{S3Key: chunkOf("v3")}}}
	v2 := &Manifest{UploadID: "v2", Prefix: "p", Encryption: &EncryptionMetadata{DataKMSKeyID: orphan.enc.KMSKeyID},
		Chunks: chunks}
	srcs := map[string]ManifestSource{
		"v3": {Bucket: "b", Key: UploadKey("p", "v3", EncryptedManifestFileNameGZ), Encrypted: true,
			KeyID: sealedK1.KMSKeyID},
		"v2": {Bucket: "b", Key: UploadKey("p", "v2", ManifestFileNameGZ)},
	}
	return f, NewReadChain("p", []*Manifest{v3, v2}, srcs)
}

// guardRuns2495 are the reads #2495's tests judge the layout by: plain
// verify, and a restore of v3's object, then of the pruned version's.
var guardRuns2495 = []struct {
	what  string
	check func(g *ManifestStorageGuard) error
}{
	{what: "verify", check: func(g *ManifestStorageGuard) error { return g.CheckHead(context.Background()) }},
	{what: "restore", check: func(g *ManifestStorageGuard) error {
		for _, key := range []string{chunkOf("v3"), chunkOf("v1")} {
			if _, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"),
				Key: aws.String(key)}); err != nil {
				return err
			}
		}
		return g.Err()
	}},
}

// TestManifestStorageGuard_JudgesAnEncryptedVersionOverACompactedOneByTheDataItNames
// pins #2495. A version prune compacted names its pruned ancestors' objects,
// and one that stores no data of its own (a deletion-only sync's) names
// only theirs. An encrypted version over it was judged only by each
// version's own data, so nothing judged it, and a read of those objects
// judged only the compacted version, whose manifest is plaintext: v3, planted
// under K1 over such a v2 whose data is under another key, was read with no
// refusal and no note, by plain verify and by restore, which then served
// whatever v3 chose to leave out. The data it names is now its evidence, as
// a version's own is.
func TestManifestStorageGuard_JudgesAnEncryptedVersionOverACompactedOneByTheDataItNames(t *testing.T) {
	other := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/bucket-default"}
	old := kmsManifestsSince.Add(-30 * 24 * time.Hour)
	compacted := kmsManifestsSince.Add(2 * time.Hour)
	for _, c := range []struct {
		name   string
		orphan storedObject
		v2On   time.Time
		own    bool
		// refused is whether each read refuses v3, noted whether one that
		// doesn't notes the pruned version's object.
		refused, noted bool
	}{
		{name: "data stored since v0.44.0", orphan: storedObject{other, sealedNow}, v2On: compacted, refused: true},
		{name: "data stored before v0.44.0, compacted since", orphan: storedObject{other, old}, v2On: compacted,
			refused: true},
		{name: "data and compaction before v0.44.0", orphan: storedObject{other, old}, v2On: old, noted: true},
		// The control: a compacted version with data of its own was judged
		// by it, and still is.
		{name: "with data of its own", orphan: storedObject{other, sealedNow}, v2On: compacted, own: true,
			refused: true},
		// Data under the key v3 is sealed under shows it is the dataset's.
		{name: "data under v3's key", orphan: sealedAt(sealedK1), v2On: compacted},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, run := range guardRuns2495 {
				f, chain := compactedPlant2495(c.orphan, c.v2On, c.own)
				g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(chain).FailReads()
				err := run.check(g)
				if !c.refused {
					require.NoError(t, err, run.what)
					noted := false
					for _, n := range g.Notes() {
						noted = noted || strings.Contains(n, "object "+chunkOf("v1"))
					}
					assert.Equal(t, c.noted, noted, "%s: a note of the pruned version's object: %q", run.what, g.Notes())
					continue
				}
				require.ErrorIs(t, err, ErrManifestKeyNotTrusted, run.what)
				object := chunkOf("v1")
				if c.own {
					object = chunkOf("v2")
				}
				assert.Contains(t, err.Error(), "object "+object, run.what)
				assert.Contains(t, err.Error(), other.KMSKeyID, run.what)
			}
		})
	}
}

// TestManifestStorageGuard_JudgesADeferredVersionByAPrunedVersionsObject pins
// #2495's read. A version none of whose data the read saw as it judged the
// chain is judged against each object of that data as it is read. A
// compacted version's evidence is the pruned versions' objects it names,
// under their roots, not its own, so a read of one judged no version left to
// it: one stored under another key between the check of the chain and its
// read was served through v3.
//
// #2569: below a sealed version, such a version leaves the sealed version
// unchecked for every read, whatever is trusted, so v3's own data isn't read
// either, and the object stored under another key since is refused with it.
func TestManifestStorageGuard_JudgesADeferredVersionByAPrunedVersionsObject(t *testing.T) {
	other := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/bucket-default"}
	f, chain := compactedPlant2495(storedObject{other, sealedNow}, kmsManifestsSince.Add(2*time.Hour), false)
	orphan := f.objects[chunkOf("v1")]
	delete(f.objects, chunkOf("v1"))
	g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(chain).FailReads()
	_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"),
		Key: aws.String(chunkOf("v3"))})
	assertUnseenBelow2569(t, err, "v3", "v2") // nothing at or below v2 was seen
	f.objects[chunkOf("v1")] = orphan
	_, err = g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"),
		Key: aws.String(chunkOf("v1"))})
	assertUnseenBelow2569(t, err, "v3", "v2")
}
