package manifest

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestKeyError_AnAgentRunWithAConfigIsNotToldToSyncForce pins #2497.
// A fleet agent run with a signed config (ghostship run, TrustIn) is told
// to list a key in its config's trust_manifest_keys, but each of these
// refusals also offered a bare `sync --force` as the way to a full version:
// another command, run outside the signed config, without the watch path's
// excludes and encryption. The agent's refusal ends with the command that
// stores one as its cycle does (fleetForceSync), so the refusal says that
// one stores it. A refusal for --trust-manifest-key names sync --force, as
// before.
//
// #2513 review, I1: the Keyless and alias forms reach only a writer with no
// key of its own (keyOver), so for an agent that is one whose config sets no
// s3_config.kms_key_id, and its cycle's command passes neither --kms-key-id
// nor --encrypt-manifest. They named "a full version under K" that "stays
// encrypted", which that command doesn't store: they name no key, and say
// the config gets one first. N2: the writer's data-key form names the key
// the command uses, the writer's own, not a key the config lists.
func TestManifestKeyError_AnAgentRunWithAConfigIsNotToldToSyncForce(t *testing.T) {
	const where = "the config's trust_manifest_keys"
	k1, k2 := sealedK1.KMSKeyID, sealedK2.KMSKeyID
	def := "arn:aws:kms:us-west-2:111122223333:key/bucket-default"
	const keyless = "set s3_config.kms_key_id and `encrypt_manifest: true` in the config first"
	// The texts, as the agent reads them (fleetFullVersionWay,
	// fleetKeylessFullWay). #2513 review 2, N-a: the keyless one is
	// sentences of its own, after the one that names the full version. The
	// #2513 review, round 3, N2: what the command stores as configured now
	// is the refusal's last words' (the cmd package's fleetForceSync), and
	// isn't said here too.
	const (
		agentWay   = "(the `sync --force` this refusal names in full at its end stores one)"
		keylessWay = "To store one encrypted, " + keyless + ": the `sync --force` a refused cycle then names in full " +
			"stores it under that key."
	)
	for _, tc := range []struct {
		name string
		e    ManifestKeyError
		flag string // what the --trust-manifest-key form says of a full version
		want string // what the agent's form says of it
		not  string // nor may it say this
	}{
		{name: "a writer's refusal of data under a key S3 doesn't name",
			e:    ManifestKeyError{UploadID: "v1", Writer: k2, Want: k2, DataKey: "p/uploads/v1/files/a", DataUploadID: "v1"},
			flag: fullVersionWays, want: agentWay},
		{name: "a writer's refusal of a plaintext version's data key",
			e: ManifestKeyError{UploadID: "v1", Writer: k2, Want: k2, DataKey: "p/uploads/v1/files/a", DataUploadID: "v1",
				Key: k1},
			flag: fullVersionWays, want: "write a full version under " + k2 + " instead, which builds on none " +
				agentWay},
		{name: "the same, judged against a key the config lists (N2)",
			e: ManifestKeyError{UploadID: "v1", Writer: k2, Want: def, Over: "v2", DataKey: "p/uploads/v1/files/a",
				DataUploadID: "v1", Key: k1},
			flag: "write a full version under " + def + " instead",
			want: "write a full version under " + k2 + " instead", not: "full version under " + def},
		{name: "a keyless writer's refusal of a change of key, which only a writer with no key gets",
			e: ManifestKeyError{UploadID: "v1", Location: "s3://b/p/uploads/v1/manifest.encrypted.json.gz", Key: k1,
				Want: def, Over: "v2", Keyless: true},
			flag: "A full version (sync --force --kms-key-id " + k1 + " --encrypt-manifest) builds on neither version, " +
				"and stays encrypted",
			want: "A full version builds on neither version. " + keylessWay + " If you don't know",
			not:  "stays encrypted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := tc.e
			assert.Contains(t, e.Error(), tc.flag, "the flag form is as before")
			e.TrustIn = where
			msg := e.Error()
			t.Log(msg)
			assert.NotContains(t, msg, "sync --force --kms-key-id", "an agent run with a config isn't told to run another command")
			assert.NotContains(t, msg, fullVersionWays)
			assert.Contains(t, msg, tc.want)
			assert.NotContains(t, msg, "--trust-manifest-key")
			if tc.not != "" {
				assert.NotContains(t, msg, tc.not)
			}
			if e.Keyless {
				assert.Contains(t, msg, keyless)
				assert.NotContains(t, msg, "As configured now", "N2: the refusal's last words say it")
				assert.NotContains(t, msg, "full version under "+k1, "it names no key its command doesn't pass")
			}
		})
	}

	t.Run("a refusal of a recorded alias, which only a writer with no key gets", func(t *testing.T) {
		k := sealedK1
		d := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: def}
		pre44 := kmsManifestsSince.Add(-24 * time.Hour)
		data := storedObject{k, pre44}
		chain := []chainVersion{{id: "v2", manifest: storedObject{d, pre44}, data: &data, claim: "alias/mine"},
			{id: "v1", encrypted: true, manifest: sealedAt(k), data: sealedData(k), claim: k.KMSKeyID}}
		ctx := context.Background()

		f, c := buildChain(chain)
		err := NewManifestStorageGuard(f, "b", "p", "v2").Chain(c).TrustListedIn(where).CheckChain(ctx)
		require.ErrorIs(t, err, ErrManifestKeyNotTrusted)
		t.Log(err)
		assert.Contains(t, err.Error(), "list "+k.KMSKeyID+" in "+where)
		assert.NotContains(t, err.Error(), "sync --force --kms-key-id", "an agent run with a config isn't told to run another command")
		assert.Contains(t, err.Error(), "or write a full version, which builds on neither version: a read of it")
		assert.Contains(t, err.Error(), "still reads both, and needs it. "+keylessWay+" If ")
		assert.NotContains(t, err.Error(), "As configured now", "N2: the refusal's last words say it")
		assert.NotContains(t, err.Error(), "full version under "+k.KMSKeyID, "it names no key its command doesn't pass")

		f, c = buildChain(chain)
		err = NewManifestStorageGuard(f, "b", "p", "v2").Chain(c).CheckChain(ctx)
		require.ErrorIs(t, err, ErrManifestKeyNotTrusted)
		assert.Contains(t, err.Error(), "or write a full version (sync --force --kms-key-id "+k.KMSKeyID+
			" --encrypt-manifest), which builds on neither version", "a read names sync --force, as before")
	})
}
