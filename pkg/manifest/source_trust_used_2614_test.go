package manifest

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// TestManifestStorageGuard_TrustUsed pins the #2614 review, round 4: a trust
// flag's effect is per run. TrustUsed says which flag let a refusal through
// on this run, as the guard's notes say, and not which flags were passed: a
// writer refuses on a flag, or stores what it writes as the manifest it read
// was stored, only when the flag let that manifest through.
func TestManifestStorageGuard_TrustUsed(t *testing.T) {
	k1 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/one"}
	k2 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/two"}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	recent := kmsManifestsSince.Add(time.Hour)
	at := func(e ObjectEncryption) storedObject { return storedObject{e, recent} }
	data := func(e ObjectEncryption) *storedObject { o := at(e); return &o }

	tests := []struct {
		name            string
		chain           []chainVersion
		trust           bool
		keys, writer    []string // TrustKeys, WriterKeys
		plaintext, used bool     // what TrustUsed reports
		refused         bool
	}{
		{name: "a genuine manifest, with both flags passed",
			chain: []chainVersion{{id: "v1", manifest: at(k1), data: data(k1)}},
			trust: true, keys: []string{k2.KMSKeyID}},
		{name: "a manifest outside KMS over data under a key, trusted",
			chain: []chainVersion{{id: "v1", manifest: at(sses3), data: data(k1)}},
			trust: true, plaintext: true},
		{name: "the same, refused without the flag",
			chain:   []chainVersion{{id: "v1", manifest: at(sses3), data: data(k1)}},
			refused: true},
		{name: "a version sealed under another key than the writer's, its key trusted",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			trust: true, keys: []string{k2.KMSKeyID}, writer: []string{k1.KMSKeyID}, used: true},
		{name: "versions sealed under the writer's key, another trusted",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			trust: true, keys: []string{k2.KMSKeyID}, writer: []string{k1.KMSKeyID}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, chain := buildChain(tc.chain)
			g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(chain).Trust(tc.trust).TrustKeys(tc.keys).
				WriterKeys(tc.writer)
			err := g.CheckChain(context.Background())
			if tc.refused {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			plaintext, keys := g.TrustUsed()
			assert.Equal(t, tc.plaintext, plaintext, "plaintext; notes: %q", g.Notes())
			assert.Equal(t, tc.used, keys, "keys; notes: %q", g.Notes())
			if !tc.plaintext && !tc.used {
				for _, n := range g.Notes() {
					assert.NotContains(t, n, "trusted on request")
				}
			}
		})
	}
}

// TestManifestStorageGuard_SampleRestRecordsNoTrust pins the #2641 review,
// round 7, 1: sampleRest, which judges nothing, went on past data under
// another key both keys of which TrustKeys names, and recorded the flag as
// used (sealedGoesOn), on a run it let nothing through. No check of the
// chain reaches it so (a walk is cut to it only at a refusal, and one trusted
// records itself), so it is asked here directly.
func TestManifestStorageGuard_SampleRestRecordsNoTrust(t *testing.T) {
	k1 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/one"}
	k2 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/two"}
	at := func(e ObjectEncryption) storedObject { return storedObject{e, kmsManifestsSince.Add(time.Hour)} }
	data := func(e ObjectEncryption) *storedObject { o := at(e); return &o }
	f, chain := buildChain([]chainVersion{{id: "v2", encrypted: true, manifest: at(k2), data: data(k2)},
		{id: "v1", manifest: at(k1), data: data(k1), claim: k1.KMSKeyID}})
	g := NewManifestStorageGuard(f, "b", "p", "v2").Chain(chain).TrustKeys([]string{k1.KMSKeyID, k2.KMSKeyID})
	g.mu.Lock()
	err := g.sampleRest(context.Background(), 1, k2.KMSKeyID)
	g.mu.Unlock()
	assert.NoError(t, err)
	_, keys := g.TrustUsed()
	assert.False(t, keys, "nothing was let through; notes: %q", g.Notes())
}

// TestManifestStorageGuard_TrustedPlaintext pins the #2638 review, round 5,
// B1: TrustedPlaintext names the versions whose plaintext manifest
// --trust-plaintext-manifest let through on this run, an older one too, so
// what a writer stores from the chain is stored as that version's manifest
// is, not as the chain's genuine head is.
func TestManifestStorageGuard_TrustedPlaintext(t *testing.T) {
	k1 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/one"}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	recent := kmsManifestsSince.Add(time.Hour)
	at := func(e ObjectEncryption) storedObject { return storedObject{e, recent} }
	data := func(e ObjectEncryption) *storedObject { o := at(e); return &o }

	tests := []struct {
		name  string
		chain []chainVersion
		trust bool
		want  []string
	}{
		{name: "a genuine chain, with the flag passed",
			chain: []chainVersion{{id: "v2", manifest: at(k1), data: data(k1)}, {id: "v1", manifest: at(k1), data: data(k1)}},
			trust: true},
		{name: "a genuine head over a version the flag let through",
			chain: []chainVersion{{id: "v2", manifest: at(k1), data: data(k1)}, {id: "v1", manifest: at(sses3), data: data(k1)}},
			trust: true, want: []string{"v1"}},
		{name: "the head the flag let through",
			chain: []chainVersion{{id: "v2", manifest: at(sses3), data: data(k1)}, {id: "v1", manifest: at(k1), data: data(k1)}},
			trust: true, want: []string{"v2"}},
		{name: "the same, refused without the flag",
			chain: []chainVersion{{id: "v2", manifest: at(k1), data: data(k1)}, {id: "v1", manifest: at(sses3), data: data(k1)}}},
		// The #2638 review, round 7: newest first, as the chain lists them,
		// a version judged by an older one's data too.
		{name: "two the flag let through, newest first",
			chain: []chainVersion{{id: "v3", manifest: at(sses3)}, {id: "v2", manifest: at(sses3), data: data(k1)},
				{id: "v1", manifest: at(k1), data: data(k1)}},
			trust: true, want: []string{"v3", "v2"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, chain := buildChain(tc.chain)
			g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(chain).Trust(tc.trust)
			err := g.CheckChain(context.Background())
			if tc.trust {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
			assert.Equal(t, tc.want, g.TrustedPlaintext(), "notes: %q", g.Notes())
		})
	}
}
