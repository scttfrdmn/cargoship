package manifest

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_TrustListedInNamesWhereAWritersKeysAreListed is
// the #2430 review's N1, and what its I1 makes of the refusal. A fleet
// agent run with a config trusts the keys its trust_manifest_keys lists,
// and refuses --trust-manifest-key (#2430 review I1). But its notes said
// "trusted on request (--trust-manifest-key K)", a flag nobody passed, and
// its refusals said to pass that flag on each run, which the agent then
// refuses. A guard told where its keys are listed names that place
// instead, in each writer note and refusal.
func TestManifestStorageGuard_TrustListedInNamesWhereAWritersKeysAreListed(t *testing.T) {
	k1, k2 := sealedK1, sealedK2
	at, data := sealedAt, sealedData
	const where = "the config's trust_manifest_keys"
	sealedUnderK1 := []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), data: data(k1)},
		{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}}
	plainUnderK1 := []chainVersion{{id: "v1", manifest: at(k1), data: data(k1)}}

	for _, tc := range []struct {
		name  string
		chain []chainVersion
	}{
		{"a version sealed under the old key", sealedUnderK1},
		{"a plaintext version whose data is under the old key", plainUnderK1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := buildChain(tc.chain)
			err := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(c).WriterKeys([]string{k2.KMSKeyID}).
				WriterSeals(true).TrustListedIn(where).CheckChain(context.Background())
			require.ErrorIs(t, err, ErrManifestKeyNotTrusted)
			assert.Contains(t, err.Error(), "a key "+where+" lists")
			assert.Contains(t, err.Error(), "list "+k1.KMSKeyID+" in "+where)
			assert.NotContains(t, err.Error(), "--trust-manifest-key", "the agent refuses the flag")

			f, c = buildChain(tc.chain)
			g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(c).WriterKeys([]string{k2.KMSKeyID}).
				WriterSeals(true).TrustKeys([]string{k1.KMSKeyID}).TrustListedIn(where)
			require.NoError(t, g.CheckChain(context.Background()))
			require.Len(t, g.Notes(), 1)
			assert.Contains(t, g.Notes()[0], "trusted on request ("+where+" lists "+k1.KMSKeyID+")")
			assert.NotContains(t, g.Notes()[0], "--trust-manifest-key")

			// Without it, the flag is named, as before.
			f, c = buildChain(tc.chain)
			g = NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(c).WriterKeys([]string{k2.KMSKeyID}).
				WriterSeals(true).TrustKeys([]string{k1.KMSKeyID})
			require.NoError(t, g.CheckChain(context.Background()))
			require.Len(t, g.Notes(), 1)
			assert.Contains(t, g.Notes()[0], "trusted on request (--trust-manifest-key "+k1.KMSKeyID+")")
		})
	}
}

// TestManifestStorageGuard_TrustListedInNamesItForAKeylessWriter is the #2430
// review 2's R1. A writer given no key, as a config agent whose config drops
// kms_key_id with drop_encryption, judges each link of the chain as a read
// does. Those refusals and notes still named --trust-manifest-key, which
// the agent refuses, and not the config's trust_manifest_keys. They name the
// list now, for a change of key's two keys too (#2421).
func TestManifestStorageGuard_TrustListedInNamesItForAKeylessWriter(t *testing.T) {
	k1, k2 := sealedK1, sealedK2
	at, data := sealedAt, sealedData
	const where = "the config's trust_manifest_keys"
	rotated := []chainVersion{{id: "v2", encrypted: true, manifest: at(k2), data: data(k2)},
		{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}}
	ctx := context.Background()

	f, c := buildChain(rotated)
	err := NewManifestStorageGuard(f, "b", "p", "v2").Chain(c).TrustKeys([]string{k1.KMSKeyID}).TrustListedIn(where).
		CheckChain(ctx)
	require.ErrorIs(t, err, ErrManifestKeyNotTrusted)
	assert.Contains(t, err.Error(), "list "+k1.KMSKeyID+" and "+k2.KMSKeyID+" in "+where)
	assert.NotContains(t, err.Error(), "--trust-manifest-key", "the agent refuses the flag")

	f, c = buildChain(rotated)
	g := NewManifestStorageGuard(f, "b", "p", "v2").Chain(c).TrustKeys([]string{k1.KMSKeyID, k2.KMSKeyID}).
		TrustListedIn(where)
	require.NoError(t, g.CheckChain(ctx))
	require.Len(t, g.Notes(), 1)
	assert.Contains(t, g.Notes()[0], "trusted on request ("+where+" lists "+k1.KMSKeyID+" and "+k2.KMSKeyID+")")
	assert.NotContains(t, g.Notes()[0], "--trust-manifest-key")

	// A reader names the flag, as before.
	f, c = buildChain(rotated)
	err = NewManifestStorageGuard(f, "b", "p", "v2").Chain(c).TrustKeys([]string{k1.KMSKeyID}).CheckChain(ctx)
	require.ErrorIs(t, err, ErrManifestKeyNotTrusted)
	assert.Contains(t, err.Error(), "pass --trust-manifest-key "+k1.KMSKeyID+" --trust-manifest-key "+k2.KMSKeyID)
}

// TestManifestStorageGuard_TrustListedInNamesItForARecordedAlias: #2421's
// round 5, merged in, refuses a plaintext version written before v0.44.0
// that records an alias, over an encrypted one, until the key that one is
// sealed under is trusted. A writer given no key judges that link as a read
// does (#2430 review 2's R1), so the refusal names the config's
// trust_manifest_keys, not the flag the agent refuses; a reader's names the
// flag.
func TestManifestStorageGuard_TrustListedInNamesItForARecordedAlias(t *testing.T) {
	k1 := sealedK1
	def := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/bucket-default"}
	pre44 := kmsManifestsSince.Add(-24 * time.Hour)
	const where = "the config's trust_manifest_keys"
	d := storedObject{k1, pre44}
	chain := []chainVersion{{id: "v2", manifest: storedObject{def, pre44}, data: &d, claim: "alias/mine"},
		{id: "v1", encrypted: true, manifest: sealedAt(k1), data: sealedData(k1), claim: k1.KMSKeyID}}
	ctx := context.Background()

	f, c := buildChain(chain)
	err := NewManifestStorageGuard(f, "b", "p", "v2").Chain(c).TrustListedIn(where).CheckChain(ctx)
	require.ErrorIs(t, err, ErrManifestKeyNotTrusted)
	assert.Contains(t, err.Error(), "records its data under alias/mine")
	assert.Contains(t, err.Error(), "list "+k1.KMSKeyID+" in "+where)
	assert.NotContains(t, err.Error(), "--trust-manifest-key", "the agent refuses the flag")

	f, c = buildChain(chain)
	g := NewManifestStorageGuard(f, "b", "p", "v2").Chain(c).TrustKeys([]string{k1.KMSKeyID}).TrustListedIn(where)
	require.NoError(t, g.CheckChain(ctx))
	assert.Contains(t, strings.Join(g.Notes(), "\n"), "trusted on request ("+where+" lists "+k1.KMSKeyID+")")

	// A reader names the flag.
	f, c = buildChain(chain)
	err = NewManifestStorageGuard(f, "b", "p", "v2").Chain(c).CheckChain(ctx)
	require.ErrorIs(t, err, ErrManifestKeyNotTrusted)
	assert.Contains(t, err.Error(), "pass --trust-manifest-key "+k1.KMSKeyID)
}
