package cmd

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestPruneDataKeys pins prune's --trust-manifest-key (#2657): key ARNs and
// key IDs, as readers take them, and "none", which names no key and vouches
// for a kept chain under no KMS key; anything else is refused.
func TestPruneDataKeys(t *testing.T) {
	const arn = "arn:aws:kms:us-east-1:123456789012:key/0f3c2a4e-2657-4c1a-9a7e-2a1b3c4d5e6f"
	const id = "0f3c2a4e-2657-4c1a-9a7e-2a1b3c4d5e70"
	for _, tc := range []struct {
		name    string
		vals    []string
		keys    []string
		aliases []string
		none    bool
		refused string
	}{
		{name: "a key ARN", vals: []string{arn}, keys: []string{arn}},
		{name: "none", vals: []string{"none"}, none: true},
		{name: "a comma list of both", vals: []string{arn + ", none," + id}, keys: []string{arn, id}, none: true},
		{name: "repeated", vals: []string{"none", arn}, keys: []string{arn}, none: true},
		// The #2657 review, round 2: an alias, as a manifest records one,
		// which vouches for that alias as recorded.
		{name: "an alias", vals: []string{"alias/cargoship-test-2657, " + arn}, keys: []string{arn},
			aliases: []string{"alias/cargoship-test-2657"}},
		{name: "alias/ alone", vals: []string{"alias/"}, refused: "or none for data under no KMS key"},
		// Round 3, finding 2: an alias ARN, as sync --kms-key-id records one.
		{name: "an alias ARN", vals: []string{"arn:aws:kms:us-east-1:123456789012:alias/cargoship-test-2657"},
			aliases: []string{"arn:aws:kms:us-east-1:123456789012:alias/cargoship-test-2657"}},
		{name: "an alias ARN with no name", vals: []string{"arn:aws:kms:us-east-1:123456789012:alias/"},
			refused: "doesn't name one KMS key"},
		{name: "None, in any case", vals: []string{"None"}, none: true},
		{name: "a name with a colon", vals: []string{"arn:cargoship-test"}, refused: "doesn't name one KMS key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var k pruneDataKeys
			var err error
			for _, v := range tc.vals {
				if err = k.Set(v); err != nil {
					break
				}
			}
			if tc.refused != "" {
				require.Error(t, err)
				assert.ErrorContains(t, err, tc.refused)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.keys, []string(k.keys))
			assert.Equal(t, tc.aliases, k.aliases)
			assert.Equal(t, tc.none, k.none)
		})
	}
}

// TestKeptChainOf pins the #2657 review, round 1, finding 1: a kept chain
// shows each KMS key its versions' data is found under, not the newest
// version's alone, and is vouched for by --trust-manifest-key naming any of
// them.
func TestKeptChainOf(t *testing.T) {
	const k1 = "0f3c2a4e-2657-4c1a-9a7e-000000000001"
	const k2 = "0f3c2a4e-2657-4c1a-9a7e-000000000002"
	kms := func(id, object, key string) manifest.VersionDataKey {
		return manifest.VersionDataKey{ID: id, Object: object, Found: true,
			Enc: manifest.ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: key}}
	}
	byID := map[string]*manifest.Manifest{"v2": {UploadID: "v2",
		Encryption: &manifest.EncryptionMetadata{DataKMSKeyID: k1}}}

	c := keptChainOf([]manifest.VersionDataKey{kms("v3", "p/uploads/v3/a", k2), kms("v2", "p/uploads/v2/a", k1)}, byID)
	assert.True(t, c.shows(k2), "the newest version's key")
	assert.True(t, c.shows(k1), "and the key of the version it builds on")
	assert.Equal(t, []keyedObject{{key: k2, object: "p/uploads/v3/a"}, {key: k1, object: "p/uploads/v2/a"}}, c.shown)
	assert.True(t, c.vouched(pruneDataKeys{keys: manifestKeys{k1}}), "a key of an older version vouches too")
	assert.False(t, c.vouched(pruneDataKeys{none: true}), "none vouches for no chain that shows a key")

	over := fmt.Errorf("HEAD: %w", manifest.ErrDataStoredOver)
	c = keptChainOf([]manifest.VersionDataKey{kms("v3", "p/uploads/v3/a", k2),
		{ID: "v2", Object: "p/uploads/v2/a", Err: over}}, byID)
	require.NotNil(t, c.unshown, "the key of v2's data can't be seen")
	assert.Equal(t, unshownVersion{id: "v2", key: k1, why: "its data was stored over since its manifest", arn: k1},
		*c.unshown)
	assert.False(t, c.shows(k1), "a key only recorded shows nothing")
	assert.True(t, c.vouched(pruneDataKeys{keys: manifestKeys{k1}}), "the operator's word for the recorded key")

	// The #2657 review, round 2: a recorded alias is vouched for by the key
	// it points at now, once resolved, or by the alias itself as recorded.
	const alias = "alias/cargoship-test-2657"
	c.unshown.key, c.unshown.arn = alias, ""
	assert.False(t, c.vouched(pruneDataKeys{keys: manifestKeys{k1}}), "an alias not resolved names no key")
	assert.True(t, c.vouched(pruneDataKeys{aliases: []string{alias}}), "the alias, as recorded")
	assert.False(t, c.vouched(pruneDataKeys{aliases: []string{alias + "-other"}}), "another alias")
	c.unshown.arn = k1
	assert.True(t, c.vouched(pruneDataKeys{keys: manifestKeys{k1}}), "the key the alias points at now")

	failed := errors.New("HEAD: 503 Service Unavailable")
	c = keptChainOf([]manifest.VersionDataKey{{ID: "v3", Object: "p/uploads/v3/a", Err: failed}}, byID)
	require.NotNil(t, c.failed)
	assert.Equal(t, "p/uploads/v3/a", c.failed.Object)
	assert.False(t, c.vouched(pruneDataKeys{none: true}), "a failed HEAD shows nothing, none included")

	c = keptChainOf([]manifest.VersionDataKey{kms("v3", "p/uploads/v3/a", "")}, byID)
	assert.True(t, c.unkeyed, "SSE-KMS with no key ID can't be compared")
}

// TestKeptChainVouchedByNone pins the #2657 review, round 4, finding 1:
// --trust-manifest-key none vouches only for a chain that shows no key and
// had no HEAD fail, a version whose data's key can't be seen and whose
// manifest records none included.
func TestKeptChainVouchedByNone(t *testing.T) {
	const k2 = "0f3c2a4e-2657-4c1a-9a7e-000000000002"
	over := fmt.Errorf("HEAD: %w", manifest.ErrDataStoredOver)
	byID := map[string]*manifest.Manifest{"v2": {UploadID: "v2"}}
	unshown := manifest.VersionDataKey{ID: "v2", Object: "p/uploads/v2/a", Err: over}
	none := pruneDataKeys{none: true}
	for _, tc := range []struct {
		name string
		keys []manifest.VersionDataKey
		want bool
	}{
		{name: "records none, and the chain shows nothing else", keys: []manifest.VersionDataKey{unshown}, want: true},
		{name: "records none, below data under a key", keys: []manifest.VersionDataKey{{ID: "v3",
			Object: "p/uploads/v3/a", Found: true, Enc: manifest.ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: k2}},
			unshown}},
		{name: "records none, below a failed HEAD", keys: []manifest.VersionDataKey{{ID: "v3",
			Object: "p/uploads/v3/a", Err: errors.New("HEAD: 503 Service Unavailable")}, unshown}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := keptChainOf(tc.keys, byID)
			require.NotNil(t, c.unshown)
			assert.Empty(t, c.unshown.key)
			assert.Equal(t, tc.want, c.vouched(none))
		})
	}
}

// TestKeptChainUnkeyedOnly pins the #2657 review, round 4, finding 2: data
// found under SSE-KMS with no key ID can't be compared, and a kept chain is
// taken as v0.54.0 took it only when it shows nothing else.
func TestKeptChainUnkeyedOnly(t *testing.T) {
	const k2 = "0f3c2a4e-2657-4c1a-9a7e-000000000002"
	kms := func(id, key string) manifest.VersionDataKey {
		return manifest.VersionDataKey{ID: id, Object: "p/uploads/" + id + "/a", Found: true,
			Enc: manifest.ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: key}}
	}
	byID := map[string]*manifest.Manifest{"v2": {UploadID: "v2"}}
	for _, tc := range []struct {
		name string
		keys []manifest.VersionDataKey
		want bool
	}{
		{name: "nothing else", keys: []manifest.VersionDataKey{kms("v3", "")}, want: true},
		{name: "over data under a key", keys: []manifest.VersionDataKey{kms("v3", ""), kms("v2", k2)}},
		{name: "under data under a key", keys: []manifest.VersionDataKey{kms("v3", k2), kms("v2", "")}},
		{name: "over a key unseen", keys: []manifest.VersionDataKey{kms("v3", ""),
			{ID: "v2", Object: "p/uploads/v2/a", Err: fmt.Errorf("HEAD: %w", manifest.ErrDataStoredOver)}}},
		{name: "over a failed HEAD", keys: []manifest.VersionDataKey{kms("v3", ""),
			{ID: "v2", Object: "p/uploads/v2/a", Err: errors.New("HEAD: 503 Service Unavailable")}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := keptChainOf(tc.keys, byID)
			assert.True(t, c.unkeyed)
			assert.Equal(t, tc.want, c.unkeyedOnly())
		})
	}
}

// TestKeyContinuityRefusalNamesAValueThatVouches pins the #2657 review, round
// 5, 2: the --trust-manifest-key value a refusal of a kept chain names
// vouches for that chain, whatever it shows: a recorded key over a chain that
// shows another, as that version's data found under it would need no flag,
// and the key a chain shows over a version that records none, which none
// doesn't vouch for (round 4, finding 1).
func TestKeyContinuityRefusalNamesAValueThatVouches(t *testing.T) {
	const k1 = "arn:aws:kms:us-east-1:123456789012:key/0f3c2a4e-2657-4c1a-9a7e-000000000001"
	const k2 = "arn:aws:kms:us-east-1:123456789012:key/0f3c2a4e-2657-4c1a-9a7e-000000000002"
	const alias = "alias/cargoship-test-2657"
	shown := []keyedObject{{key: k2, object: "p/uploads/v3/a"}}
	for _, tc := range []struct {
		name string
		c    keptChain
		want string
	}{
		{name: "a key shown", c: keptChain{shown: shown}, want: k2},
		{name: "a key recorded over a key shown", want: k1,
			c: keptChain{shown: shown, unshown: &unshownVersion{id: "v2", key: k1, arn: k1, why: "x"}}},
		{name: "none recorded over a key shown", want: k2,
			c: keptChain{shown: shown, unshown: &unshownVersion{id: "v2", why: "x"}}},
		{name: "none recorded", c: keptChain{unshown: &unshownVersion{id: "v2", why: "x"}}, want: "none"},
		{name: "nothing shown", want: "none"},
		{name: "an alias resolved", want: k1, c: keptChain{unshown: &unshownVersion{id: "v2", key: alias, arn: k1, why: "x"}}},
		{name: "an alias unresolved", want: alias, c: keptChain{unshown: &unshownVersion{id: "v2", key: alias, why: "x",
			unresolved: errors.New("AccessDeniedException")}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kept := keptDataOf("v3", tc.c)
			require.Equal(t, tc.want, kept.vouch())
			var flag pruneDataKeys
			require.NoError(t, flag.Set(kept.vouch()))
			assert.True(t, tc.c.vouched(flag), "the value the refusal names vouches")
			removed := keptData{id: "v1", key: "arn:aws:kms:us-east-1:123456789012:key/other", object: "p/uploads/v1/a"}
			assert.Contains(t, keyContinuityRefusal("b", kept, removed, 0), "pass --trust-manifest-key "+shellArg(tc.want))
		})
	}
}

// TestDeletedParts pins the #2657 review, round 6: the data a prune
// deletes of a removed version is judged in each upload root it is in, by
// a copy of the version naming that root's objects, and the entries that
// name none.
func TestDeletedParts(t *testing.T) {
	const (
		prefix = "ds"
		v1     = "20261201-0123456789abcdef"
		v2     = "20261202-0123456789abcdef"
	)
	in := func(id, name string) string { return manifest.UploadKey("", id, "files/"+name) }
	m := &manifest.Manifest{UploadID: v2,
		Chunks: []manifest.ChunkEntry{{S3Key: in(v1, "c0")}, {S3Key: in(v2, "c1")}},
		Files: []manifest.FileEntry{{Path: "a", S3Key: in(v1, "a")}, {Path: "b", S3Key: in(v2, "b")},
			{Path: "d", S3Key: "d"}, {Path: "in-chunk"}, {Path: "kept", S3Key: in(v1, "kept")}}}
	at := manifest.NewObjectKeys(m, prefix)
	goneOf := func(keys ...string) map[string]bool {
		gone := map[string]bool{}
		for _, k := range keys {
			gone[at.Key(k)] = true
		}
		return gone
	}
	all := goneOf(in(v1, "c0"), in(v2, "c1"), in(v1, "a"), in(v2, "b"), "d")
	require.Equal(t, prefix+"/"+in(v1, "a"), at.Key(in(v1, "a")))
	keysOf := func(p *manifest.Manifest) (chunks, files []string) {
		for _, e := range p.Chunks {
			chunks = append(chunks, e.S3Key)
		}
		for _, e := range p.Files {
			files = append(files, e.Path)
		}
		return chunks, files
	}
	tests := []struct {
		name   string
		gone   map[string]bool
		chunks [][]string
		files  [][]string
	}{
		{name: "each root, in the order they come, and none", gone: all,
			chunks: [][]string{{in(v1, "c0")}, {in(v2, "c1")}, nil},
			files:  [][]string{{"a", "in-chunk"}, {"b", "in-chunk"}, {"d", "in-chunk"}}},
		{name: "one root", gone: goneOf(in(v1, "a"), in(v1, "c0")),
			chunks: [][]string{{in(v1, "c0")}}, files: [][]string{{"a", "in-chunk"}}},
		{name: "nothing deleted", gone: map[string]bool{},
			chunks: [][]string{nil}, files: [][]string{{"in-chunk"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parts := deletedParts(m, prefix, tt.gone)
			require.Len(t, parts, len(tt.chunks))
			for i, p := range parts {
				chunks, files := keysOf(p)
				assert.Equal(t, tt.chunks[i], chunks, "part %d's chunks", i)
				assert.ElementsMatch(t, tt.files[i], files, "part %d's files", i)
				assert.Equal(t, v2, p.UploadID)
			}
			assert.Len(t, m.Files, 5, "m is unchanged")
		})
	}
}
