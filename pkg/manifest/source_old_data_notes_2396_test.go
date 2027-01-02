package manifest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// oldDataNote is the phrase each note of an encrypted version's data stored
// before v0.44.0 says; namedInNote is how many more versions it names by
// upload.
const (
	oldDataNote = "were stored before v0.44.0"
	namedInNote = 5
)

// TestManifestStorageGuard_OneNoteForTheOldDataOfManyVersions pins #2396
// item 2, its first half. An encrypted version over plaintext versions whose
// data and manifests were stored before v0.44.0, under another key than the
// encrypted version's (as releases before v0.43.0 stored a --kms-key-id
// upload's data under the bucket's default key, #946), is judged against the
// data of each, and got one near-identical note for each version, on every
// restore, download, browse and verify: fifty for fifty versions. Those
// notes are now one, which names the first version's data, and the others by
// count and upload.
func TestManifestStorageGuard_OneNoteForTheOldDataOfManyVersions(t *testing.T) {
	bucketDefault := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/bucket-default"}
	old := kmsManifestsSince.Add(-30 * 24 * time.Hour)
	for _, n := range []int{1, 2, 8} {
		t.Run(fmt.Sprintf("%d old versions", n), func(t *testing.T) {
			chain := []chainVersion{{id: "top", encrypted: true, manifest: sealedAt(sealedK1), data: sealedData(sealedK1),
				claim: sealedK1.KMSKeyID}}
			var ids []string
			for i := n; i >= 1; i-- {
				id := fmt.Sprintf("v%d", i)
				ids = append(ids, id)
				d := storedObject{bucketDefault, old}
				chain = append(chain, chainVersion{id: id, manifest: storedObject{bucketDefault, old}, data: &d,
					claim: sealedK1.KMSKeyID})
			}
			readAll := func(g *ManifestStorageGuard) error {
				for _, id := range append([]string{"top"}, ids...) {
					if _, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"),
						Key: aws.String(chunkOf(id))}); err != nil {
						return err
					}
				}
				return g.Err()
			}
			for _, run := range []struct {
				what  string
				check func(g *ManifestStorageGuard) error
			}{
				{what: "verify", check: func(g *ManifestStorageGuard) error { return g.CheckHead(context.Background()) }},
				{what: "restore", check: readAll},
				// One guard judges the chain, then reads each version's data:
				// a version is counted once, the note's first too.
				{what: "verify, then restore", check: func(g *ManifestStorageGuard) error {
					return errors.Join(g.CheckHead(context.Background()), readAll(g))
				}},
			} {
				f, c := buildChain(chain)
				g := NewManifestStorageGuard(f, "b", "p", "top").Chain(c).FailReads()
				require.NoError(t, run.check(g), run.what)
				var notes []string
				for _, note := range g.Notes() {
					if strings.Contains(note, oldDataNote) {
						notes = append(notes, note)
					}
				}
				require.Len(t, notes, 1, "%s: one note for the old data of %d versions: %q", run.what, n, notes)
				note := notes[0]
				assert.Contains(t, note, "upload "+ids[0]+"'s manifest", run.what)
				if n == 1 {
					assert.NotContains(t, note, "more version", run.what)
					continue
				}
				versions := "versions"
				if n-1 == 1 {
					versions = "version"
				}
				assert.Contains(t, note, fmt.Sprintf("The same is true of the data of %d more %s", n-1, versions), run.what)
				for _, id := range ids[1:min(len(ids), 1+namedInNote)] {
					assert.Contains(t, note, id, run.what)
				}
				if n-1 > namedInNote {
					assert.Contains(t, note, fmt.Sprintf("and %d more", n-1-namedInNote), run.what)
				}
			}
		})
	}
}

// TestManifestStorageGuard_ARefusalSaysACompactedVersionsManifestIsNewerThanItsData
// pins #2396 item 1. dataset prune's compaction stores a version's manifest
// again, so S3 dates it after its data. A dataset a release up to v0.30.0
// wrote, in a bucket whose default is SSE-KMS under K_b, compacted, and then
// synced with --kms-key-id K1 --encrypt-manifest, was refused: the data the
// compacted version names was stored before v0.44.0 under K_b, which a
// release before v0.43.0 stored a --kms-key-id upload's data under (#946),
// but the compacted manifest is dated since, so no note excuses it. The
// refusal didn't say why. It now names compaction as a likely cause, with
// both dates.
func TestManifestStorageGuard_ARefusalSaysACompactedVersionsManifestIsNewerThanItsData(t *testing.T) {
	bucketDefault := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/bucket-default"}
	old := kmsManifestsSince.Add(-30 * 24 * time.Hour)
	compacted := kmsManifestsSince.Add(2 * time.Hour)
	// #3168: a pruned ancestor's, which the compaction names; the test put it
	// at the prefix root, where a release up to v0.30.0 stored a direct
	// upload's (#591), which no release since v0.58.0 reads.
	pruned := UploadKey("p", "v1", "files/a.txt")
	f := &storageFakeS3{objects: map[string]storedObject{
		pruned:                                   {bucketDefault, old},
		chunkOf("v3"):                            {sealedK1, sealedNow},
		UploadKey("p", "v2", ManifestFileNameGZ): {bucketDefault, compacted},
		UploadKey("p", "v3", EncryptedManifestFileNameGZ): {sealedK1, sealedNow},
	}}
	v3 := &Manifest{UploadID: "v3", Prefix: "p", PreviousManifestID: "v2",
		Encryption: &EncryptionMetadata{DataKMSKeyID: sealedK1.KMSKeyID}, Chunks: []ChunkEntry{{S3Key: chunkOf("v3")}}}
	v2 := &Manifest{UploadID: "v2", Prefix: "p", Encryption: &EncryptionMetadata{DataKMSKeyID: sealedK1.KMSKeyID},
		Chunks: []ChunkEntry{{S3Key: pruned}}}
	srcs := map[string]ManifestSource{
		"v3": {Bucket: "b", Key: UploadKey("p", "v3", EncryptedManifestFileNameGZ), Encrypted: true,
			KeyID: sealedK1.KMSKeyID},
		"v2": {Bucket: "b", Key: UploadKey("p", "v2", ManifestFileNameGZ)},
	}
	for _, run := range []struct {
		what  string
		check func(g *ManifestStorageGuard) error
	}{
		{what: "verify", check: func(g *ManifestStorageGuard) error { return g.CheckHead(context.Background()) }},
		{what: "restore", check: func(g *ManifestStorageGuard) error {
			_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"),
				Key: aws.String(pruned)})
			return err
		}},
	} {
		g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(NewReadChain("p", []*Manifest{v3, v2}, srcs)).FailReads()
		err := run.check(g)
		require.ErrorIs(t, err, ErrManifestKeyNotTrusted, run.what)
		msg := err.Error()
		require.Contains(t, msg, "object "+pruned, "%s: the test tests nothing otherwise", run.what)
		for _, s := range []string{
			"upload v2's manifest was stored on " + compacted.UTC().Format(time.DateOnly) + ", after its data (on " +
				old.UTC().Format(time.DateOnly) + ")",
			"dataset prune's compaction stores a version's manifest again",
			"If upload v2 was compacted",
			// #2493 review nit 3: compaction explains the data's age, not
			// the key the encrypted manifest is sealed under.
			"not the key upload v3's manifest is sealed under",
			"only if " + sealedK1.KMSKeyID + " is this dataset's key",
			"--trust-manifest-key",
		} {
			assert.Contains(t, msg, s, run.what)
		}
	}
	// A plaintext version whose manifest is as old as its data was excused
	// (a note), and one that names no other version's data wasn't compacted:
	// neither refusal says so.
	f.objects[UploadKey("p", "v2", ManifestFileNameGZ)] = storedObject{bucketDefault, old}
	g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(NewReadChain("p", []*Manifest{v3, v2}, srcs))
	require.NoError(t, g.CheckHead(context.Background()), "a manifest as old as its data excuses it")
	f.objects[UploadKey("p", "v2", ManifestFileNameGZ)] = storedObject{bucketDefault, compacted}
	delete(f.objects, pruned)
	own := chunkOf("v2")
	f.objects[own] = storedObject{bucketDefault, old}
	v2.Chunks = []ChunkEntry{{S3Key: own}}
	err := NewManifestStorageGuard(f, "b", "p", "v3").Chain(NewReadChain("p", []*Manifest{v3, v2}, srcs)).
		CheckHead(context.Background())
	require.ErrorIs(t, err, ErrManifestKeyNotTrusted)
	require.Contains(t, err.Error(), "object "+own)
	assert.NotContains(t, err.Error(), "compaction", "a version that names only its own data isn't taken to be compacted")
}

// TestManifestStorageGuard_OldDataUnderTwoKeysIsTwoNotes pins #2493 review
// nit 2: the note of old data is one for each encrypted manifest and each
// key the data is under. Old data under K_b and under K_c are two notes, each
// of its own version: one note would name the second as "1 more version",
// stored "the same way", which it isn't.
func TestManifestStorageGuard_OldDataUnderTwoKeysIsTwoNotes(t *testing.T) {
	kb := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/bucket-default"}
	kc := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/older-default"}
	old := kmsManifestsSince.Add(-30 * 24 * time.Hour)
	db, dc := storedObject{kb, old}, storedObject{kc, old}
	chain := []chainVersion{
		{id: "top", encrypted: true, manifest: sealedAt(sealedK1), data: sealedData(sealedK1), claim: sealedK1.KMSKeyID},
		{id: "v2", manifest: storedObject{kb, old}, data: &db, claim: sealedK1.KMSKeyID},
		{id: "v1", manifest: storedObject{kc, old}, data: &dc, claim: sealedK1.KMSKeyID},
	}
	f, c := buildChain(chain)
	g := NewManifestStorageGuard(f, "b", "p", "top").Chain(c)
	require.NoError(t, g.CheckHead(context.Background()))
	var notes []string
	for _, note := range g.Notes() {
		if strings.Contains(note, oldDataNote) {
			notes = append(notes, note)
		}
	}
	require.Len(t, notes, 2, "%q", notes)
	assert.Contains(t, notes[0], "under "+kb.KMSKeyID)
	assert.Contains(t, notes[0], "upload v2's manifest")
	assert.Contains(t, notes[1], "under "+kc.KMSKeyID)
	assert.Contains(t, notes[1], "upload v1's manifest")
	for _, note := range notes {
		assert.NotContains(t, note, "more version")
	}
}

// TestManifestStorageGuard_OldDataUnderTwoEncryptedManifestsIsTwoNotes pins
// the rest of #2493 review nit 2 (round 2): the note of old data is one for
// each encrypted manifest, too. top and v2 are each sealed under K1 over a
// plaintext version whose data and manifest were stored before v0.44.0
// under K_b. One note would charge v1's data to top's manifest, as "1 more
// version", though it is what v2's manifest is judged by.
func TestManifestStorageGuard_OldDataUnderTwoEncryptedManifestsIsTwoNotes(t *testing.T) {
	kb := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/bucket-default"}
	old := kmsManifestsSince.Add(-30 * 24 * time.Hour)
	db := storedObject{kb, old}
	chain := []chainVersion{
		{id: "top", encrypted: true, manifest: sealedAt(sealedK1), data: sealedData(sealedK1), claim: sealedK1.KMSKeyID},
		{id: "v3", manifest: storedObject{kb, old}, data: &db, claim: sealedK1.KMSKeyID},
		{id: "v2", encrypted: true, manifest: sealedAt(sealedK1), data: sealedData(sealedK1), claim: sealedK1.KMSKeyID},
		{id: "v1", manifest: storedObject{kb, old}, data: &db, claim: sealedK1.KMSKeyID},
	}
	f, c := buildChain(chain)
	g := NewManifestStorageGuard(f, "b", "p", "top").Chain(c)
	require.NoError(t, g.CheckHead(context.Background()))
	var notes []string
	for _, note := range g.Notes() {
		if strings.Contains(note, oldDataNote) {
			notes = append(notes, note)
		}
	}
	require.Len(t, notes, 2, "%q", notes)
	assert.Contains(t, notes[0], "upload top's encrypted manifest")
	assert.Contains(t, notes[0], "the data of upload v3,")
	assert.Contains(t, notes[1], "upload v2's encrypted manifest")
	assert.Contains(t, notes[1], "the data of upload v1,")
	for _, note := range notes {
		assert.NotContains(t, note, "more version")
	}
}
