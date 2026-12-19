package manifest

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_DataOutsideKMSUnderAnAliasThatIsntResolvedShowsNothing
// pins R2-B1 of PR #2582's security review, round 2. Data outside KMS
// under a manifest that records a KMS key was judged so only when that key
// was resolved, so for an alias a role couldn't resolve (no KMS client,
// kms:DescribeKey denied, as the docs' restore-only role is, or the alias not
// found) the planter's SSE-S3 overwrite read with Ka and
// --trust-plaintext-manifest, and a writer under Ka built on it. What the
// manifest records shows it, whichever key the alias names: the version
// sealed over it is left unchecked, whatever is trusted, and the way out
// names the alias as recorded.
func TestManifestStorageGuard_DataOutsideKMSUnderAnAliasThatIsntResolvedShowsNothing(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	v3 := chainVersion{id: "v3", encrypted: true, manifest: sealedAt(ka), data: sealedData(ka)}
	v1 := outside2582(alias2582, plaintextOverEncryptedSince, ObjectEncryption{Algorithm: "AES256"})
	for _, cant := range []struct {
		name string
		r    func() KeyDescriber
	}{
		{name: "no KMS client", r: func() KeyDescriber { return nil }},
		{name: "kms:DescribeKey denied", r: func() KeyDescriber { return &aliases2582{err: denied2582} }},
		{name: "the alias not found", r: func() KeyDescriber { return &aliases2582{} }},
	} {
		for _, trust := range []struct {
			name  string
			plain bool
			keys  []string
		}{
			{name: "nothing trusted"},
			{name: "Ka and plaintext manifests trusted", plain: true, keys: []string{ka.KMSKeyID}},
			{name: "every key and plaintext manifests trusted", plain: true, keys: []string{ka.KMSKeyID, kds.KMSKeyID}},
		} {
			for _, read := range []string{chunkOf("v3"), chunkOf("v1")} {
				t.Run(cant.name+", "+trust.name+", "+read, func(t *testing.T) {
					g, err := readAlias2582(t, []chainVersion{v3, v1}, read, cant.r(), trust.plain, trust.keys...)
					require.Error(t, err, "v1's data is outside KMS, and its manifest records %s", alias2582)
					var ue *ManifestUncheckedError
					require.ErrorAs(t, g.Err(), &ue, "left unchecked, whatever is trusted: %v", err)
					assert.Equal(t, "v1", ue.Below)
					assert.ErrorIs(t, ue.Err, ErrDataOutsideRecordedKey)
					msg := ue.Error()
					assert.Contains(t, msg, recordedMismatch2575+alias2582+". No CargoShip writer")
					assert.Contains(t, msg, "store it again under "+alias2582+", the KMS key its manifest records (aws s3 "+
						"cp with --sse aws:kms --sse-kms-key-id "+alias2582+", onto itself)")
					assert.NotContains(t, msg, "SSE-C", "N6: in its own words, not a HEAD's")
				})
			}
		}
		for _, tc := range []struct {
			name  string
			chain []chainVersion
			seals bool
		}{
			{name: "a writer sealing over it", chain: []chainVersion{v1}, seals: true},
			{name: "a writer over a version sealed over it", chain: []chainVersion{v3, v1}},
		} {
			t.Run(cant.name+", "+tc.name, func(t *testing.T) {
				f, c := buildChain(tc.chain)
				g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(c).Trust(true).
					TrustKeys([]string{kds.KMSKeyID}).WriterKeys([]string{ka.KMSKeyID}).WriterSeals(tc.seals)
				if r := cant.r(); r != nil {
					g.AliasResolver(r)
				}
				err := g.CheckChain(context.Background())
				require.Error(t, err, "a writer doesn't build on a version every read leaves unchecked")
				assert.ErrorIs(t, err, ErrManifestUnchecked)
				assert.ErrorIs(t, err, ErrDataOutsideRecordedKey)
				assert.Contains(t, err.Error(), "Store upload v1's data again under "+alias2582+", the KMS key its "+
					"manifest records")
			})
		}
	}
}

// TestManifestStorageGuard_AnAliasKMSMayNotFailToResolveAgainLeavesItUnchecked
// pins N2 of PR #2582's security review, round 2, as the coordinator
// decided it. A recorded alias that kms:DescribeKey couldn't resolve for a
// failure KMS or the network may not repeat (a throttle, a 5xx, a timeout)
// was noted, and the version judged as before: the E2 overwrite under an
// alias read with no flag while KMS throttled the reader. It is left
// unchecked now, for a retry to get past, as a HEAD of its data that failed
// so is (#2541), and a writer refuses it. A reader that may not resolve it
// (kms:DescribeKey denied, the alias not found, no KMS client) notes it, as
// before.
func TestManifestStorageGuard_AnAliasKMSMayNotFailToResolveAgainLeavesItUnchecked(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	v3 := chainVersion{id: "v3", encrypted: true, manifest: sealedAt(ka), data: sealedData(ka)}
	v1 := overwritten2575("v1", kds, ka)
	v1.claim = alias2582
	for _, fail := range []struct {
		name string
		err  error
	}{
		{name: "a throttle", err: sdkHeadError(http.StatusBadRequest, "ThrottlingException", "Rate exceeded")},
		{name: "a 5xx", err: sdkHeadError(http.StatusInternalServerError, "KMSInternalException", "internal error")},
		{name: "a dependency timeout", err: sdkHeadError(http.StatusServiceUnavailable, "DependencyTimeoutException",
			"timed out")},
		{name: "no answer", err: fmt.Errorf("operation error KMS: DescribeKey: %w", context.DeadlineExceeded)},
	} {
		for _, keys := range [][]string{nil, {ka.KMSKeyID, kds.KMSKeyID}} {
			for _, read := range []string{chunkOf("v3"), chunkOf("v1")} {
				t.Run(fail.name+", "+strings.Join(keys, ",")+", "+read, func(t *testing.T) {
					r := &aliases2582{err: fail.err}
					g, err := readAlias2582(t, []chainVersion{v3, v1}, read, r, false, keys...)
					require.Error(t, err, "the key the alias names isn't shown")
					var ue *ManifestUncheckedError
					require.ErrorAs(t, g.Err(), &ue, "%v", err)
					assert.Equal(t, "v1", ue.Below)
					assert.ErrorIs(t, ue.Err, ErrAliasUnresolved)
					assert.ErrorIs(t, ue.Err, fail.err)
					msg := ue.Error()
					assert.Contains(t, msg, "upload v1's manifest records its data under "+alias2582+", and kms:DescribeKey "+
						"of it failed")
					assert.Contains(t, msg, "That is a failure KMS or the network may not repeat")
					assert.NotContains(t, strings.Join(g.Notes(), "\n"), "couldn't resolve", "not read as before")
					assert.Equal(t, 1, r.calls, "once per alias per read")
				})
			}
		}
		t.Run(fail.name+", a writer under Ka", func(t *testing.T) {
			f, c := buildChain([]chainVersion{v1})
			g := NewManifestStorageGuard(f, "b", "p", "v1").Chain(c).WriterKeys([]string{ka.KMSKeyID}).WriterSeals(true).
				AliasResolver(&aliases2582{err: fail.err})
			err := g.CheckChain(context.Background())
			require.Error(t, err)
			assert.ErrorIs(t, err, ErrManifestUnchecked)
			assert.ErrorIs(t, err, ErrAliasUnresolved)
			assert.Contains(t, err.Error(), "run the command again")
		})
	}
}

// TestManifestStorageGuard_AWriterGivenAnAliasJudgesItRecordedAsItsOwnKey
// pins N1 of PR #2582's security review, round 2. A writer given an alias
// (--kms-key-id alias/..., a fleet config's kms_key_id) records it in its
// plaintext versions. It resolved its own alias with the request it seals
// under it with, but judged a version recording that alias by kms:DescribeKey,
// which a write-only fleet writer may not make: the policy `ghostship init
// --mint` mints allows none. So each cycle noted the alias, and one that S3
// refused each HEAD of data, which judges such a version by its record alone,
// was refused. The alias as the writer is given it (WriterKeys) is its own.
func TestManifestStorageGuard_AWriterGivenAnAliasJudgesItRecordedAsItsOwnKey(t *testing.T) {
	ka := sealedK1
	v1 := chainVersion{id: "v1", manifest: sealedAt(ka), data: sealedData(ka), claim: alias2582}
	forbidden := sdkHeadError(http.StatusForbidden, "Forbidden", "Forbidden")
	for _, denied := range []bool{true, false} {
		for _, r := range []*aliases2582{nil, {err: denied2582}} {
			t.Run(fmt.Sprintf("S3 refuses its data HEADs %t, a KMS client %t", denied, r != nil), func(t *testing.T) {
				f, c := buildChain([]chainVersion{v1})
				if denied {
					denyData2573(f, forbidden)
				}
				g := NewManifestStorageGuard(f, "b", "p", "v1").Chain(c).WriterKeys([]string{ka.KMSKeyID, alias2582}).
					WriterSeals(true)
				if r != nil {
					g.AliasResolver(r)
					defer func() { assert.Zero(t, r.calls, "no kms:DescribeKey of its own key") }()
				}
				require.NoError(t, g.CheckChain(context.Background()), "the alias v1 records is this writer's own key")
				assert.NotContains(t, strings.Join(g.Notes(), "\n"), "couldn't resolve")
			})
		}
	}
	t.Run("a writer given another key", func(t *testing.T) {
		f, c := buildChain([]chainVersion{v1})
		denyData2573(f, forbidden)
		g := NewManifestStorageGuard(f, "b", "p", "v1").Chain(c).WriterKeys([]string{sealedK2.KMSKeyID}).WriterSeals(true)
		err := g.CheckChain(context.Background())
		require.Error(t, err, "an alias that isn't the writer's, and that it can't resolve, is judged as recorded")
		assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
		assert.Contains(t, err.Error(), alias2582)
	})
}
