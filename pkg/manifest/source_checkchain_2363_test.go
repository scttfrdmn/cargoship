package manifest

import (
	"context"
	"testing"

	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_CheckChainJudgesEncryptedVersions pins #2363. The
// check a writer makes of the chain it builds on (sync, upload --incremental,
// a ghostship cycle) skipped encrypted versions, while #2300's readers judge
// each by the key it is sealed under. So a writer built every new version on
// a version planted under another key the writer may decrypt with, and each
// inherited its deletions, until a read refused the dataset.
//
// #2363 review 2: a writer builds only on versions sealed under the key it
// stores the dataset under (WriterKeys, its --kms-key-id) or a key
// --trust-manifest-key names (TrustKeys), for no request: data stored under
// a version's key shows nothing its envelope doesn't. After a move to a new
// key, that is the old key trusted, on each run while a version sealed under
// it is in the chain.
func TestManifestStorageGuard_CheckChainJudgesEncryptedVersions(t *testing.T) {
	k1, k2, k3 := sealedK1, sealedK2, sealedK3
	at, data := sealedAt, sealedData
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	throttled := &smithy.GenericAPIError{Code: "SlowDown", Message: "Please reduce your request rate"}
	w1, w2 := []string{k1.KMSKeyID}, []string{k2.KMSKeyID}

	tests := []struct {
		name       string
		chain      []chainVersion
		headErr    map[string]error
		writerKeys []string
		trustKeys  []string
		wantRefus  string   // the newest version refused, "" for none
		wantWant   string   // the key it was judged against
		wantOver   string   // the version above it, which builds on it
		wantMore   int      // the older versions under its key
		wantRefuss int      // how many refusals; 0 for one, when wantRefus is set
		wantUnchkd bool     // ErrManifestUnchecked, not a refusal
		wantNotes  []string // what each note says
		wantHeads  int
	}{
		{name: "a chain sealed under the writer's key takes no request",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), data: data(k1)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			writerKeys: w1},
		{name: "a version resealed under another key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2), data: data(k1)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			writerKeys: w1, wantRefus: "v2", wantWant: k1.KMSKeyID},
		{name: "a version planted from metadata under another key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			writerKeys: w1, wantRefus: "v2", wantWant: k1.KMSKeyID},
		{name: "the same, its key trusted",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			writerKeys: w1, trustKeys: []string{k2.KMSKeyID},
			wantNotes: []string{"trusted on request (--trust-manifest-key " + k2.KMSKeyID + "): upload v2's"}},
		{name: "a move to a new key: the version under the old key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			writerKeys: w2, wantRefus: "v1", wantWant: k2.KMSKeyID, wantOver: "v2"},
		{name: "the same, the old key trusted",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			writerKeys: w2, trustKeys: []string{k1.KMSKeyID},
			wantNotes: []string{"trusted on request (--trust-manifest-key " + k1.KMSKeyID + "): upload v1's"}},
		{name: "the first sync under the new key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			writerKeys: w2, wantRefus: "v2", wantWant: k2.KMSKeyID, wantMore: 1},
		{name: "the same, the old key trusted, noted once",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			writerKeys: w2, trustKeys: []string{k1.KMSKeyID},
			wantNotes: []string{"trusted on request (--trust-manifest-key " + k1.KMSKeyID + "): the encrypted manifests " +
				"of 2 versions this writer builds on, the newest upload v2, are sealed under KMS key " + k1.KMSKeyID}},
		{name: "trusting another key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			writerKeys: []string{k3.KMSKeyID}, trustKeys: []string{k3.KMSKeyID}, wantRefus: "v2", wantWant: k3.KMSKeyID,
			wantRefuss: 2},
		{name: "an encrypted version over a plaintext one under another key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", manifest: at(k1), data: data(k1)}},
			writerKeys: w1, wantRefus: "v2", wantWant: k1.KMSKeyID, wantHeads: -1},
		{name: "an encrypted version over a plaintext one under its key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), data: data(k1)},
				{id: "v1", manifest: at(k1), data: data(k1)}},
			writerKeys: w1, wantHeads: -1},
		{name: "a single version sealed under the key of its data",
			chain:      []chainVersion{{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			writerKeys: w1},
		{name: "a single version resealed under another key",
			chain:      []chainVersion{{id: "v1", encrypted: true, manifest: at(k2), data: data(k1)}},
			writerKeys: w1, wantRefus: "v1", wantWant: k1.KMSKeyID},
		{name: "a single version sealed under another key, with its data",
			chain:      []chainVersion{{id: "v1", encrypted: true, manifest: at(k2), data: data(k2)}},
			writerKeys: w1, wantRefus: "v1", wantWant: k1.KMSKeyID},
		// A writer S3 won't let HEAD the data (a write-only fleet writer)
		// needs no HEAD.
		{name: "a single version whose data the writer may not HEAD",
			chain:      []chainVersion{{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			headErr:    map[string]error{chunkOf("v1"): denied},
			writerKeys: w1},
		{name: "a bottom version under another key, its data gone",
			chain:      []chainVersion{{id: "v1", encrypted: true, manifest: at(k2)}, {id: "v0", encrypted: true, manifest: at(k2)}},
			writerKeys: w1, wantRefus: "v1", wantWant: k1.KMSKeyID, wantMore: 1},
		{name: "a plaintext version whose HEAD fails is unchecked, an encrypted one takes none",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), data: data(k1)},
				{id: "v1", manifest: at(k1), data: data(k1)}},
			headErr: map[string]error{chunkOf("v1"): throttled}, writerKeys: w1, wantUnchkd: true, wantHeads: 1},
		{name: "a version the read opened without learning its key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), unsealed: true},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			writerKeys: w1, trustKeys: []string{k1.KMSKeyID}, wantRefus: "v2"},
		// A writer given no key is refused an encrypted HEAD by its caller
		// (no weaker encryption); each link is judged as a read judges it.
		{name: "a writer given no key, over a chain sealed under one key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), data: data(k1)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}}},
		{name: "a writer given no key, over a key change",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			wantRefus: "v2", wantWant: k1.KMSKeyID},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, chain := buildChain(tc.chain)
			f.headErr = tc.headErr
			g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(chain).TrustKeys(tc.trustKeys).
				WriterKeys(tc.writerKeys)
			err := g.CheckChain(context.Background())
			switch {
			case tc.wantUnchkd:
				require.ErrorIs(t, err, ErrManifestUnchecked)
				assert.NotErrorIs(t, err, ErrManifestDowngrade)
			case tc.wantRefus == "":
				require.NoError(t, err)
			default:
				var ke *ManifestKeyError
				require.ErrorAs(t, err, &ke)
				assert.Equal(t, tc.wantRefus, ke.UploadID)
				assert.Equal(t, tc.wantWant, ke.Want)
				assert.Equal(t, tc.wantOver, ke.Over)
				assert.Equal(t, tc.wantMore, ke.More)
				assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
				assert.ErrorIs(t, err, ErrManifestDowngrade)
				assert.NotErrorIs(t, err, ErrManifestUnchecked)
				want := max(tc.wantRefuss, 1)
				joined, ok := err.(interface{ Unwrap() []error })
				require.True(t, ok, "%T", err)
				assert.Len(t, joined.Unwrap(), want, "one refusal a key: %v", err)
			}
			require.Len(t, g.Notes(), len(tc.wantNotes), "%q", g.Notes())
			for i, n := range tc.wantNotes {
				assert.Contains(t, g.Notes()[i], n)
			}
			if tc.wantHeads >= 0 {
				assert.Equal(t, tc.wantHeads, f.heads, "no request for an encrypted version")
			}
		})
	}
}

// TestManifestKeyError_AWritersRefusalSaysWhatToTrust pins what a writer's
// refusal says (#2363 review 2): the key refused and the key it was judged
// against, the version above it, that a key nobody knows means the dataset
// was tampered with, and that only the key refused is to be trusted, on
// each run.
func TestManifestKeyError_AWritersRefusalSaysWhatToTrust(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  ManifestKeyError
		want []string
	}{
		{name: "the version the writer would write over",
			err: ManifestKeyError{UploadID: "v2", Location: "s3://b/p/uploads/v2/manifest.encrypted.json.gz", Key: "OLD",
				Want: "NEW", Writer: "NEW", More: 3},
			want: []string{"upload v2's encrypted manifest s3://b/p/uploads/v2/manifest.encrypted.json.gz is sealed under " +
				"KMS key OLD (and so are 3 older versions of the chain), and this writer would seal the version it writes " +
				"over it under NEW", "its own key (NEW)", "If OLD isn't a key you know", "tampered with",
				"(its key before a move to NEW), pass --trust-manifest-key OLD on each run while a version sealed under it " +
					"is in the chain"}},
		{name: "a version below one under the writer's key",
			err: ManifestKeyError{UploadID: "v1", Location: "s3://b/p/uploads/v1/manifest.encrypted.json.gz", Key: "OTHER",
				Want: "K", Writer: "K", Over: "v2"},
			want: []string{"sealed under KMS key OTHER, and upload v2, which builds on it, is sealed under K",
				"pass --trust-manifest-key OTHER on each run"}},
		{name: "a version below a plaintext one",
			err:  ManifestKeyError{UploadID: "v1", Location: "s3://b/l", Key: "OTHER", Writer: "K", Over: "v2"},
			want: []string{"upload v2, which builds on it, isn't sealed under a key this writer knows", "a move to K"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := tc.err.Error()
			for _, w := range tc.want {
				assert.Contains(t, msg, w)
			}
			assert.NotContains(t, msg, "--trust-manifest-key "+tc.err.Writer, "never says to trust the writer's own key")
		})
	}
}
