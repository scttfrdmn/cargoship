package manifest

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	kmstypes "github.com/aws/aws-sdk-go-v2/service/kms/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// aliases2582 is a KMS that resolves each alias it holds to its key ARN, as
// kms:DescribeKey does, and refuses every request with err when that is set.
// calls counts the requests.
type aliases2582 struct {
	keys  map[string]string
	err   error
	calls int
}

func (a *aliases2582) DescribeKey(_ context.Context, in *kms.DescribeKeyInput, _ ...func(*kms.Options)) (*kms.DescribeKeyOutput,
	error) {
	a.calls++
	if a.err != nil {
		return nil, a.err
	}
	arn, ok := a.keys[aws.ToString(in.KeyId)]
	if !ok {
		return nil, &kmstypes.NotFoundException{Message: aws.String("Alias " + aws.ToString(in.KeyId) + " is not found.")}
	}
	return &kms.DescribeKeyOutput{KeyMetadata: &kmstypes.KeyMetadata{Arn: aws.String(arn)}}, nil
}

// denied2582 is KMS refusing a role kms:DescribeKey.
var denied2582 = sdkHeadError(http.StatusBadRequest, "AccessDeniedException",
	"User is not authorized to perform: kms:DescribeKey")

// alias2582 is the alias the versions of #2582's B1 rows record their data
// under, as the docs give --kms-key-id.
const alias2582 = "alias/dataset"

// readAlias2582 reads key through chain with trust and keys trusted, its
// aliases resolved by r (none when nil).
func readAlias2582(t *testing.T, chain []chainVersion, key string, r KeyDescriber, plain bool,
	keys ...string) (*ManifestStorageGuard, error) {
	t.Helper()
	f, c := buildChain(chain)
	g := NewManifestStorageGuard(f, "b", "p", chain[0].id).Chain(c).Trust(plain).TrustKeys(keys).FailReads()
	if r != nil {
		g.AliasResolver(r)
	}
	_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(key)})
	return g, err
}

// TestManifestStorageGuard_ARecordedAliasIsJudgedByTheKeyItNames pins B1 of
// PR #2582's security review, round 1. #2575 judged a version whose
// manifest records a key ARN or key ID by that key, and skipped one that
// records an alias, as the docs give --kms-key-id (alias/my-key): its data
// stored again under the planter's key Ka, with its manifest, and a version
// they sealed under Ka over it, read with no flag and no note. A recorded
// alias is resolved now, once per alias per read (kms:DescribeKey), and the
// version is judged by the key it names: under another key, its data is a
// change of key, which needs both keys trusted, as an alias re-pointed since
// the data was stored does. A reader that can't resolve it notes the alias,
// and reads as before.
func TestManifestStorageGuard_ARecordedAliasIsJudgedByTheKeyItNames(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	sealed := func(id string, k ObjectEncryption) chainVersion {
		return chainVersion{id: id, encrypted: true, manifest: sealedAt(k), data: sealedData(k)}
	}
	overwritten := func(id, claim string) chainVersion {
		v := overwritten2575(id, kds, ka)
		v.claim = claim
		return v
	}
	resolves := func(to ObjectEncryption) *aliases2582 {
		return &aliases2582{keys: map[string]string{alias2582: to.KMSKeyID,
			"arn:aws:kms:us-west-2:111122223333:alias/dataset": to.KMSKeyID}}
	}
	for _, recorded := range []string{alias2582, "arn:aws:kms:us-west-2:111122223333:alias/dataset"} {
		chain := []chainVersion{sealed("v3", ka), overwritten("v1", recorded)}
		for _, trust := range []struct {
			name  string
			plain bool
			keys  []string
		}{
			{name: "nothing trusted"},
			{name: "the seal key trusted", keys: []string{ka.KMSKeyID}},
			{name: "the key the alias names trusted", keys: []string{kds.KMSKeyID}},
			{name: "plaintext manifests and the seal key trusted", plain: true, keys: []string{ka.KMSKeyID}},
		} {
			for _, read := range []string{chunkOf("v3"), chunkOf("v1")} {
				t.Run(recorded+", its data stored again under Ka, "+trust.name+", "+read, func(t *testing.T) {
					_, err := readAlias2582(t, chain, read, resolves(kds), trust.plain, trust.keys...)
					assertRecordedMismatch2575(t, err, "v3", "v1", ka.KMSKeyID, recorded+", which names "+kds.KMSKeyID+" now")
				})
			}
		}
		t.Run(recorded+", its data stored again under Ka, both keys trusted", func(t *testing.T) {
			g, err := readAlias2582(t, chain, chunkOf("v3"), resolves(kds), false, ka.KMSKeyID, kds.KMSKeyID)
			require.NoError(t, err, "a change of key between two keys trusted")
			require.NoError(t, g.Err())
			assert.Contains(t, strings.Join(g.Notes(), "\n"), recordedMismatch2575+recorded+", which names "+kds.KMSKeyID)
		})
	}
	t.Run("an alias that names the data's key reads", func(t *testing.T) {
		v1 := chainVersion{id: "v1", manifest: sealedAt(ka), data: sealedData(ka), claim: alias2582}
		for _, read := range []string{chunkOf("v3"), chunkOf("v1")} {
			g, err := readAlias2582(t, []chainVersion{sealed("v3", ka), v1}, read, resolves(ka), false)
			require.NoError(t, err)
			require.NoError(t, g.Err())
			assert.Empty(t, g.Notes())
		}
	})
	t.Run("an alias re-pointed since the data was stored needs both keys", func(t *testing.T) {
		// The dataset's own history: v1 stored under K1 while the alias named
		// it, and v3 sealed under K1; the alias names K2 now.
		k1, k2 := ka, kds
		chain := []chainVersion{sealed("v3", k1),
			{id: "v1", manifest: sealedAt(k1), data: sealedData(k1), claim: alias2582}}
		_, err := readAlias2582(t, chain, chunkOf("v3"), resolves(k2), false, k1.KMSKeyID)
		assertRecordedMismatch2575(t, err, "v3", "v1", k1.KMSKeyID, alias2582+", which names "+k2.KMSKeyID+" now")
		assert.Contains(t, err.Error(), alias2582+", the alias upload v1's manifest records, names "+k2.KMSKeyID+
			" now: re-pointed since that data was stored, it shows that move too")
		_, err = readAlias2582(t, chain, chunkOf("v3"), resolves(k2), false, k1.KMSKeyID, k2.KMSKeyID)
		require.NoError(t, err, "both keys trusted")
	})
	t.Run("resolved once per alias per read", func(t *testing.T) {
		r := resolves(ka)
		chain := []chainVersion{sealed("v4", ka),
			{id: "v2", manifest: sealedAt(ka), data: sealedData(ka), claim: alias2582},
			{id: "v1", manifest: sealedAt(ka), data: sealedData(ka), claim: alias2582}}
		for _, read := range []string{chunkOf("v4"), chunkOf("v2"), chunkOf("v1")} {
			f, c := buildChain(chain)
			g := NewManifestStorageGuard(f, "b", "p", "v4").Chain(c).FailReads().AliasResolver(r)
			_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(read)})
			require.NoError(t, err)
		}
		assert.Equal(t, 3, r.calls, "one DescribeKey for each of three reads, two versions recording the alias")
	})
	for _, cant := range []struct {
		name string
		r    KeyDescriber
		why  string
	}{
		{name: "a reader S3 refuses kms:DescribeKey", r: &aliases2582{err: denied2582}, why: "AccessDeniedException"},
		{name: "a reader with no KMS client", why: "no KMS client"},
	} {
		t.Run(cant.name+" notes the alias, and reads as before", func(t *testing.T) {
			chain := []chainVersion{sealed("v3", ka), overwritten("v1", alias2582)}
			g, err := readAlias2582(t, chain, chunkOf("v3"), cant.r, false)
			require.NoError(t, err, "the gap stays open for a reader that can't resolve the alias")
			require.NoError(t, g.Err())
			notes := strings.Join(g.Notes(), "\n")
			assert.Contains(t, notes, "upload v1's manifest records its data under "+alias2582+", an alias this reader "+
				"couldn't resolve to the key it names (kms:DescribeKey: ")
			assert.Contains(t, notes, cant.why)
			assert.Contains(t, notes, "Give this reader kms:DescribeKey on the alias to check it")
			assert.Equal(t, 1, strings.Count(notes, "an alias this reader couldn't resolve"), "noted once")
		})
	}
	t.Run("plain verify", func(t *testing.T) {
		f, c := buildChain([]chainVersion{sealed("v3", ka), overwritten("v1", alias2582)})
		g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).AliasResolver(resolves(kds))
		assertRecordedMismatch2575(t, g.CheckHead(context.Background()), "v3", "v1", ka.KMSKeyID,
			alias2582+", which names "+kds.KMSKeyID+" now")
	})
}

// TestManifestStorageGuard_AWriterJudgesARecordedAliasByTheKeyItNames is
// B1 for a writer under Ka: the key a version's manifest records as an alias
// is the key the alias names, refused unless it is the writer's own or
// trusted. One it can't resolve is noted, and judged as before.
func TestManifestStorageGuard_AWriterJudgesARecordedAliasByTheKeyItNames(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	v1 := overwritten2575("v1", kds, ka)
	v1.claim = alias2582
	chain := []chainVersion{deletionOnly2515("d", ka), v1}
	check := func(r KeyDescriber, keys ...string) (*ManifestStorageGuard, error) {
		f, c := buildChain(chain)
		g := NewManifestStorageGuard(f, "b", "p", "d").Chain(c).Trust(true).TrustKeys(keys).
			WriterKeys([]string{ka.KMSKeyID}).WriterSeals(true)
		if r != nil {
			g.AliasResolver(r)
		}
		return g, g.CheckChain(context.Background())
	}
	resolves := &aliases2582{keys: map[string]string{alias2582: kds.KMSKeyID}}
	_, err := check(resolves)
	require.Error(t, err, "the alias names Kds, and v1's data is under Ka")
	assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
	assert.Contains(t, err.Error(), "is stored under KMS key "+ka.KMSKeyID+", "+recordedMismatch2575+alias2582+
		", which names "+kds.KMSKeyID+" now")
	assert.Contains(t, err.Error(), "--trust-manifest-key "+kds.KMSKeyID)

	g, err := check(resolves, kds.KMSKeyID)
	require.NoError(t, err, "the key the alias names trusted")
	assert.Contains(t, strings.Join(g.Notes(), "\n"), alias2582+", which names "+kds.KMSKeyID+" now")

	g, err = check(&aliases2582{err: denied2582})
	require.NoError(t, err, "as before, for a writer that can't resolve it")
	assert.Contains(t, strings.Join(g.Notes(), "\n"), "an alias this writer couldn't resolve")
}

// outside2582 is plaintext version v1 of B2 of PR #2582's security review,
// round 1: its data object and then its manifest, which records claim,
// stored again with SSE-S3, which takes no KMS key, the manifest as manifest,
// an hour after the data, which is stored on dataAt.
func outside2582(claim string, dataAt time.Time, manifest ObjectEncryption) chainVersion {
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	return chainVersion{id: "v1", manifest: storedObject{manifest, dataAt.Add(time.Hour)}, data: &storedObject{sses3, dataAt},
		claim: claim}
}

// TestManifestStorageGuard_DataOutsideKMSUnderARecordedKeyShowsNothing pins
// B2 of PR #2582's security review, round 1: v1's data, and its unedited
// manifest, recording Kds, stored again with SSE-S3, and v3 sealed under the
// planter's key Ka over it. Data outside KMS showed no key, so the walk
// below v3 passed on, and v1's own check refused its manifest stored outside
// KMS while it records a key, which --trust-plaintext-manifest got past: v3
// was refused for its key alone, and read with Ka and that flag. Its manifest
// stored again under Ka took no flag at all. No CargoShip writer since
// v0.52.0 stores a version's data outside KMS while its manifest records a
// key, so that data was stored again, and shows nothing: v3 is left
// unchecked, whatever is trusted, as for data stored over (#2541). Data
// stored before v0.52.0, as a resume that added --kms-key-id stored what it
// uploaded first (#1527), and a v0.51.x create upload --resume without the
// upload's --kms-key-id the rest (#1624), and a version that records no key,
// read as before. #2598 review round 2, R2-B2: the cut-off was v0.51.0's
// release; the rows dated at plaintextOverEncryptedSince are at the cut-off
// now, which B2 takes in, and the row before it moved with it.
func TestManifestStorageGuard_DataOutsideKMSUnderARecordedKeyShowsNothing(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	since := plaintextOverEncryptedSince
	v3 := chainVersion{id: "v3", encrypted: true, manifest: sealedAt(ka), data: sealedData(ka)}
	for _, tc := range []struct {
		name  string
		v1    chainVersion
		r     KeyDescriber
		named string // the key the way out names
	}{
		{name: "its manifest stored again with SSE-S3", v1: outside2582(kds.KMSKeyID, since, sses3), named: kds.KMSKeyID},
		{name: "its manifest stored again under Ka", v1: outside2582(kds.KMSKeyID, since, ka), named: kds.KMSKeyID},
		{name: "its manifest recording an alias", v1: outside2582(alias2582, since, sses3),
			r: &aliases2582{keys: map[string]string{alias2582: kds.KMSKeyID}}, named: alias2582},
	} {
		chain := []chainVersion{v3, tc.v1}
		for _, trust := range []struct {
			name  string
			plain bool
			keys  []string
		}{
			{name: "nothing trusted"},
			{name: "Ka trusted", keys: []string{ka.KMSKeyID}},
			{name: "Ka and plaintext manifests trusted", plain: true, keys: []string{ka.KMSKeyID}},
			{name: "every key and plaintext manifests trusted", plain: true,
				keys: []string{ka.KMSKeyID, kds.KMSKeyID, "arn:aws:kms:us-west-2:111122223333:key/aws-s3-managed"}},
		} {
			for _, read := range []string{chunkOf("v3"), chunkOf("v1")} {
				t.Run(tc.name+", "+trust.name+", "+read, func(t *testing.T) {
					g, err := readAlias2582(t, chain, read, tc.r, trust.plain, trust.keys...)
					require.Error(t, err, "v1's data outside KMS under a manifest recording Kds shows nothing")
					var ue *ManifestUncheckedError
					require.ErrorAs(t, g.Err(), &ue, "left unchecked, whatever is trusted: %v", err)
					assert.Equal(t, "v3", ue.UploadID)
					assert.Equal(t, "v1", ue.Below)
					assert.ErrorIs(t, ue.Err, ErrDataOutsideRecordedKey)
					msg := ue.Error()
					assert.Contains(t, msg, "upload v1's data object s3://b/"+chunkOf("v1")+" is stored with SSE-S3 (AES256), "+
						"not under a KMS key, on ")
					assert.Contains(t, msg, recordedMismatch2575)
					assert.Contains(t, msg, "no trust flag gets past this")
					assert.Contains(t, msg, "store it again under "+tc.named+", the KMS key its manifest records (aws s3 cp "+
						"with --sse aws:kms --sse-kms-key-id "+tc.named+", onto itself)", "n2: the way out names the key v1 records")
				})
			}
		}
		t.Run(tc.name+", plain verify", func(t *testing.T) {
			f, c := buildChain(chain)
			g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).Trust(true).TrustKeys([]string{ka.KMSKeyID})
			if tc.r != nil {
				g.AliasResolver(tc.r)
			}
			err := g.CheckHead(context.Background())
			require.Error(t, err)
			var ue *ManifestUncheckedError
			require.ErrorAs(t, err, &ue)
			assert.ErrorIs(t, ue.Err, ErrDataOutsideRecordedKey)
		})
	}
	for _, tc := range []struct {
		name  string
		v1    chainVersion
		plain bool // v1's own check refuses its manifest, which this flag gets past
	}{
		{name: "data stored before v0.52.0, as a v0.51.x create upload --resume without its --kms-key-id stored it",
			v1: outside2582(kds.KMSKeyID, keyedResumesSince.Add(-24*time.Hour), kds)},
		{name: "a version that records no key", v1: outside2582("", since, sses3)},
	} {
		t.Run(tc.name+" reads as before", func(t *testing.T) {
			g, err := readAlias2582(t, []chainVersion{v3, tc.v1}, chunkOf("v3"), nil, tc.plain)
			require.NoError(t, err)
			require.NoError(t, g.Err())
		})
	}
}

// TestManifestStorageGuard_AWriterJudgesDataOutsideKMSUnderARecordedKey is
// B2 for a writer under Ka, sealing over v1 or building on a version sealed
// over it: every read leaves such a version unchecked, so the writer
// refuses it, whatever is trusted, and names the key v1 records to store its
// data again under.
func TestManifestStorageGuard_AWriterJudgesDataOutsideKMSUnderARecordedKey(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	v1 := outside2582(kds.KMSKeyID, plaintextOverEncryptedSince, ObjectEncryption{Algorithm: "AES256"})
	for _, tc := range []struct {
		name  string
		chain []chainVersion
		seals bool
	}{
		{name: "sealing over it", chain: []chainVersion{v1}, seals: true},
		{name: "over a version sealed over it",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: sealedAt(ka), data: sealedData(ka)}, v1}},
	} {
		for _, keys := range [][]string{nil, {kds.KMSKeyID}} {
			t.Run(tc.name+", "+strings.Join(keys, ","), func(t *testing.T) {
				f, c := buildChain(tc.chain)
				g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(c).Trust(true).TrustKeys(keys).
					WriterKeys([]string{ka.KMSKeyID}).WriterSeals(tc.seals)
				err := g.CheckChain(context.Background())
				require.Error(t, err, "a writer doesn't build on a version every read leaves unchecked")
				assert.ErrorIs(t, err, ErrManifestUnchecked)
				assert.True(t, errors.Is(err, ErrDataOutsideRecordedKey), "%v", err)
				msg := err.Error()
				assert.Contains(t, msg, "no flag gets past this")
				assert.Contains(t, msg, "Store upload v1's data again under "+kds.KMSKeyID+", the KMS key its manifest "+
					"records (aws s3 cp with --sse aws:kms --sse-kms-key-id "+kds.KMSKeyID+")")
			})
		}
	}
}

// TestManifestStorageGuard_TheWaysOutNameTheKeyAVersionRecords pins n2 of
// PR #2582's security review, round 1. The ways out of a version left
// unchecked for data below it (#2541, #2569) said to store that data again
// "under the dataset's KMS key", which after a rotation reads as the new
// one, a change of key #2575 now judges. They name the key the version's
// manifest records, which a read judges it by.
func TestManifestStorageGuard_TheWaysOutNameTheKeyAVersionRecords(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	v3 := chainVersion{id: "v3", encrypted: true, manifest: sealedAt(ka), data: sealedData(ka)}
	lost := chainVersion{id: "v1", manifest: sealedAt(kds), foreign: []string{chunkOf("v1")}, claim: kds.KMSKeyID}
	way := "store upload v1's missing data objects again, under " + kds.KMSKeyID + ", the KMS key its manifest records, " +
		"or write a full version"

	f, c := buildChain([]chainVersion{v3, lost})
	g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).FailReads()
	_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(chunkOf("v3"))})
	require.Error(t, err)
	var ue *ManifestUncheckedError
	require.ErrorAs(t, g.Err(), &ue)
	assert.Contains(t, ue.Error(), way, "a read")

	f, c = buildChain([]chainVersion{lost})
	g = NewManifestStorageGuard(f, "b", "p", "v1").Chain(c).Trust(true).WriterKeys([]string{ka.KMSKeyID}).WriterSeals(true)
	err = g.CheckChain(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), way, "a writer")

	// One that records no key: the dataset's, as before.
	lost.claim = ""
	f, c = buildChain([]chainVersion{v3, lost})
	g = NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).FailReads()
	_, err = g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(chunkOf("v3"))})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "store upload v1's missing data objects again, under the dataset's KMS key")
}
