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
func TestManifestKeyError_AnAgentRunWithAConfigIsNotToldToSyncForce(t *testing.T) {
	const where = "the config's trust_manifest_keys"
	k1, k2 := sealedK1.KMSKeyID, sealedK2.KMSKeyID
	def := "arn:aws:kms:us-west-2:111122223333:key/bucket-default"
	for _, tc := range []struct {
		name string
		e    ManifestKeyError
		flag string // what the --trust-manifest-key form says of a full version
	}{
		{"a writer's refusal of data under a key S3 doesn't name",
			ManifestKeyError{UploadID: "v1", Writer: k2, Want: k2, DataKey: "p/uploads/v1/files/a", DataUploadID: "v1"},
			fullVersionWays},
		{"a writer's refusal of a plaintext version's data key",
			ManifestKeyError{UploadID: "v1", Writer: k2, Want: k2, DataKey: "p/uploads/v1/files/a", DataUploadID: "v1",
				Key: k1},
			fullVersionWays},
		{"a keyless writer's refusal of a change of key",
			ManifestKeyError{UploadID: "v1", Location: "s3://b/p/uploads/v1/manifest.encrypted.json.gz", Key: k1,
				Want: def, Over: "v2", Keyless: true},
			"A full version (sync --force --kms-key-id " + k1 + " --encrypt-manifest) builds on neither"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := tc.e
			assert.Contains(t, e.Error(), tc.flag, "the flag form names sync --force")
			e.TrustIn = where
			msg := e.Error()
			assert.NotContains(t, msg, "sync --force", "an agent run with a config isn't told to run another command")
			assert.Contains(t, msg, "(the command this refusal ends with stores one)")
			assert.NotContains(t, msg, "--trust-manifest-key")
		})
	}

	t.Run("a refusal of a recorded alias", func(t *testing.T) {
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
		assert.Contains(t, err.Error(), "list "+k.KMSKeyID+" in "+where)
		assert.NotContains(t, err.Error(), "sync --force", "an agent run with a config isn't told to run another command")
		assert.Contains(t, err.Error(), "or write a full version under "+k.KMSKeyID+
			" (the command this refusal ends with stores one), which builds on neither version")

		f, c = buildChain(chain)
		err = NewManifestStorageGuard(f, "b", "p", "v2").Chain(c).CheckChain(ctx)
		require.ErrorIs(t, err, ErrManifestKeyNotTrusted)
		assert.Contains(t, err.Error(), "or write a full version (sync --force --kms-key-id "+k.KMSKeyID+
			" --encrypt-manifest), which builds on neither version", "a read names sync --force, as before")
	})
}
