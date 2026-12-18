package manifest

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deniedNote2573 starts the note a writer makes of a plaintext version whose
// data S3 refused it the HEAD of (#2573 review round 3, B1).
const deniedNote2573 = "this writer couldn't check the data of upload "

// denyData2573 makes S3 refuse every HEAD of data in f with err, as it
// refuses a write-only fleet writer, which may read its manifests but no
// data (#613): each object but the manifests.
func denyData2573(f *storageFakeS3, err error) {
	if f.headErr == nil {
		f.headErr = map[string]error{}
	}
	for k := range f.objects {
		if !strings.HasSuffix(k, "/"+ManifestFileNameGZ) && !strings.HasSuffix(k, "/"+EncryptedManifestFileNameGZ) {
			f.headErr[k] = err
		}
	}
}

// TestManifestStorageGuard_AWriterJudgesADataHEADS3RefusedByTheKeyItsManifestRecords
// pins #2573's review round 3, B1 (option a). Since #2569 a writer refused a
// plaintext version below a version sealed over it, or below the one it
// would seal, none of whose data it saw, whatever was trusted: that covered
// a HEAD S3 refused (403). S3 refuses a write-only fleet writer (#613) each
// HEAD of data, so every such writer that turned on encrypt_manifest over its
// own plaintext dataset was refused on every cycle, where main and v0.53.0
// build on it. A 403 that shows no object missing is judged by the key the
// version's manifest records, as main judged it and as CheckChain's doc
// says, with a note that a read that may read the data checks it. The
// refusal of another key recorded names the key to trust, and no permission.
// Data shown missing (404) still refuses, and reads are unchanged: a reader
// S3 refuses the HEAD leaves the version sealed over it unchecked (#2569).
func TestManifestStorageGuard_AWriterJudgesADataHEADS3RefusedByTheKeyItsManifestRecords(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	forbidden := sdkHeadError(http.StatusForbidden, "Forbidden", "Forbidden")
	plain := func(id string, k ObjectEncryption, claim string) chainVersion {
		return chainVersion{id: id, manifest: sealedAt(k), data: sealedData(k), claim: claim}
	}
	sealed := func(id string) chainVersion {
		return chainVersion{id: id, encrypted: true, manifest: sealedAt(ka), data: sealedData(ka)}
	}
	const where = "the fleet config's trust_manifest_keys"
	writer := func(f *storageFakeS3, c *ReadChain, head string, seals, fleet bool, trust []string) *ManifestStorageGuard {
		g := NewManifestStorageGuard(f, "b", "p", head).Chain(c).TrustKeys(trust).WriterKeys([]string{ka.KMSKeyID}).
			WriterSeals(seals)
		if fleet {
			g = g.TrustListedIn(where)
		}
		return g
	}

	for _, tc := range []struct {
		name  string
		chain []chainVersion
		seals bool // the writer would seal over a plaintext HEAD
		fleet bool // an agent run with a config (TrustListedIn)
		trust []string
		// recorded is the key v1's manifest records, as the note names it.
		recorded string
	}{
		{name: "sealing over its own plaintext HEAD", chain: []chainVersion{plain("v1", ka, ka.KMSKeyID)}, seals: true,
			recorded: ka.KMSKeyID},
		{name: "sealing over its own plaintext HEAD, an agent run with a config",
			chain: []chainVersion{plain("v1", ka, ka.KMSKeyID)}, seals: true, fleet: true, recorded: ka.KMSKeyID},
		{name: "building on a version sealed over its plaintext dataset",
			chain: []chainVersion{sealed("v2"), plain("v1", ka, ka.KMSKeyID)}, recorded: ka.KMSKeyID},
		{name: "building on a version sealed over it, an agent run with a config",
			chain: []chainVersion{sealed("v2"), plain("v1", ka, ka.KMSKeyID)}, fleet: true, recorded: ka.KMSKeyID},
		{name: "sealing over a deletion-only version over it",
			chain: []chainVersion{deletionOnly2515("d", ka), plain("v1", ka, ka.KMSKeyID)}, seals: true,
			recorded: ka.KMSKeyID},
		{name: "a manifest that records no key", chain: []chainVersion{plain("v1", ka, "")}, seals: true,
			recorded: "it records none"},
		{name: "a manifest that records another key, trusted", chain: []chainVersion{plain("v1", kds, kds.KMSKeyID)},
			seals: true, trust: []string{kds.KMSKeyID}, recorded: kds.KMSKeyID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := buildChain(tc.chain)
			denyData2573(f, forbidden)
			g := writer(f, c, tc.chain[0].id, tc.seals, tc.fleet, tc.trust)
			require.NoError(t, g.CheckChain(context.Background()), "a writer that may read no data builds on it")
			notes := strings.Join(g.Notes(), "\n")
			assert.Contains(t, notes, deniedNote2573+"v1, a plaintext version it builds on: S3 refused the HEAD of "+
				chunkOf("v1"))
			assert.Contains(t, notes, "judged by the key its manifest records ("+tc.recorded+")")
			assert.Contains(t, notes, "(S3 answers 403 for each HEAD of data a write-only writer makes, and for a "+
				"missing object to one without s3:ListBucket)", "review round 4, nit a: both causes")
			assert.Contains(t, notes, "A read of the dataset that may read its data checks it")
			assert.NotContains(t, notes, "s3:GetObject", "a write-only writer may read no data, by design")
			assert.Equal(t, 1, strings.Count(notes, deniedNote2573), "noted once:\n%s", notes)
			if tc.trust != nil {
				assert.Contains(t, notes, "trusted on request (--trust-manifest-key "+kds.KMSKeyID+"): upload v1, a "+
					"plaintext version this "+
					"writer builds on, whose data this writer may not read (S3 refused the HEAD of "+chunkOf("v1")+
					"), records its data under KMS key "+kds.KMSKeyID)
			}
		})
	}

	// The key the manifest records is judged as a key shown below: another
	// one than the writer's is refused unless trusted, naming the key, and no
	// permission.
	for _, tc := range []struct {
		name  string
		chain []chainVersion
		seals bool
		fleet bool
	}{
		{name: "sealing over a version whose manifest records another key",
			chain: []chainVersion{plain("v1", kds, kds.KMSKeyID)}, seals: true},
		{name: "sealing over the deletion-only plant over it",
			chain: []chainVersion{deletionOnly2515("d", ka), plain("v1", kds, kds.KMSKeyID)}, seals: true},
		{name: "over a version sealed over it, an agent run with a config",
			chain: []chainVersion{sealed("v3"), deletionOnly2515("d", ka), plain("v1", kds, kds.KMSKeyID)}, fleet: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := buildChain(tc.chain)
			denyData2573(f, forbidden)
			err := writer(f, c, tc.chain[0].id, tc.seals, tc.fleet, nil).CheckChain(context.Background())
			require.Error(t, err, "another key recorded is judged")
			assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
			assert.NotErrorIs(t, err, ErrManifestUnchecked, "a key to trust, not data unseen")
			msg := err.Error()
			assert.Contains(t, msg, "upload v1, a plaintext version, records its data under KMS key "+kds.KMSKeyID+
				", and this writer may not read that data to see how it is stored (S3 refused the HEAD of "+
				chunkOf("v1")+")")
			if tc.fleet {
				assert.Contains(t, msg, "list "+kds.KMSKeyID+" in "+where)
			} else {
				assert.Contains(t, msg, "--trust-manifest-key "+kds.KMSKeyID)
			}
			assert.NotContains(t, msg, "s3:GetObject", "a write-only writer may read no data, by design")
			assert.NotContains(t, msg, "kms:Decrypt")
		})
	}

	// Data shown missing still refuses a writer, whatever is trusted: every
	// read leaves a version sealed over it unchecked (#2569).
	missing := func(f *storageFakeS3) { delete(f.objects, chunkOf("v1")) }
	twoObjects := plain("v1", ka, ka.KMSKeyID)
	second := UploadKey("p", "v1", "shard-0/chunk-1.tar.zst")
	twoObjects.foreign = []string{second}
	twoObjects.extra = map[string]storedObject{second: sealedAt(ka)}
	for _, tc := range []struct {
		name  string
		chain []chainVersion
		gone  func(*storageFakeS3)
		seals bool
	}{
		{name: "sealing over its plaintext HEAD, its object missing", chain: []chainVersion{plain("v1", ka, ka.KMSKeyID)},
			gone: missing, seals: true},
		{name: "building on a version sealed over it, its object missing",
			chain: []chainVersion{sealed("v2"), plain("v1", ka, ka.KMSKeyID)}, gone: missing},
		{name: "one object missing, and S3 refusing the HEAD of the next", chain: []chainVersion{twoObjects},
			gone: func(f *storageFakeS3) {
				missing(f)
				f.headErr = map[string]error{second: forbidden}
			}, seals: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := buildChain(tc.chain)
			tc.gone(f)
			g := writer(f, c, tc.chain[0].id, tc.seals, false, []string{ka.KMSKeyID, kds.KMSKeyID})
			err := g.Trust(true).CheckChain(context.Background())
			require.Error(t, err, "a writer doesn't build a version every read refuses")
			assert.ErrorIs(t, err, ErrManifestUnchecked)
			assert.Contains(t, err.Error(), "upload v1: its data wasn't seen")
			assert.Contains(t, err.Error(), "s3://b/"+chunkOf("v1"), "review round 4, nit b: the object missing, "+
				"why it is refused, is named")
			assert.NotContains(t, err.Error(), "give it s3:GetObject", "a writer is told no permission to give")
			assert.NotContains(t, strings.Join(g.Notes(), "\n"), deniedNote2573)
		})
	}

	// Review round 4, nit b: a read names the object missing before the
	// HEAD S3 refused, as a writer does.
	t.Run("a read, one object missing and S3 refusing the HEAD of the next", func(t *testing.T) {
		f, c := buildChain([]chainVersion{sealed("v2"), twoObjects})
		missing(f)
		f.headErr = map[string]error{second: forbidden}
		g := NewManifestStorageGuard(f, "b", "p", "v2").Chain(c).TrustKeys([]string{ka.KMSKeyID}).Trust(true).
			FailReads()
		_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"),
			Key: aws.String(chunkOf("v2"))})
		assertUnseenBelow2569(t, err, "v2", "v1")
		msg := uncheckedBelow2569(err, "v2").Error()
		assert.Contains(t, msg, "s3://b/"+chunkOf("v1")+" isn't there, nor at any other key a read looks for it at, "+
			"and S3 refused the HEAD of the next (HEAD s3://b/"+second+": ")
	})

	// Reads are unchanged: S3 refusing a reader the HEAD of v1's data leaves
	// the version sealed over it unchecked, whatever is trusted (#2569).
	t.Run("a read through the version sealed over it", func(t *testing.T) {
		f, c := buildChain([]chainVersion{sealed("v2"), plain("v1", ka, ka.KMSKeyID)})
		f.headErr = map[string]error{chunkOf("v1"): forbidden}
		g := NewManifestStorageGuard(f, "b", "p", "v2").Chain(c).TrustKeys([]string{ka.KMSKeyID}).Trust(true).
			FailReads()
		_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"),
			Key: aws.String(chunkOf("v2"))})
		assertUnseenBelow2569(t, err, "v2", "v1")
		assertDenied2573(t, uncheckedBelow2569(err, "v2"), true)
	})
}
