package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestResolvePreviousManifest_AKeylessAgentIsToldToSetAKeyFirst pins I1 of
// the #2513 review. The Keyless and alias forms of a key refusal reach only
// a writer with no key of its own (manifest's keyOver), so for an agent run
// with a config, one whose config sets no s3_config.kms_key_id. They said the
// command the cycle's refusal ends with stores "a full version under K",
// which "stays encrypted", but that command passes neither --kms-key-id nor
// --encrypt-manifest: it stores one with a plaintext manifest. The refusal
// names no key the command doesn't pass, and says to set one in the config
// first.
func TestResolvePreviousManifest_AKeylessAgentIsToldToSetAKeyFirst(t *testing.T) {
	const (
		key = "arn:aws:kms:us-west-2:111122223333:key/11111111-1111-1111-1111-111111111111"
		def = "arn:aws:kms:us-west-2:111122223333:key/bucket-default"
	)
	at := "s3://b/nas/writers/w1/uploads/v1/" + manifest.EncryptedManifestFileNameGZ
	for _, tc := range []struct {
		name string
		err  *manifest.ManifestKeyError
	}{
		{"a change of key over a plaintext version", &manifest.ManifestKeyError{UploadID: "v1", Location: at, Key: key,
			Want: def, Over: "v2", Keyless: true, TrustIn: configTrustList}},
		{"a recorded alias", &manifest.ManifestKeyError{UploadID: "v1", Location: at, Key: key, Alias: "alias/mine",
			Over: "v2", OverLocation: "s3://b/nas/writers/w1/uploads/v2/" + manifest.ManifestFileNameGZ,
			TrustIn: configTrustList}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := syncRunParams{bucket: "b", prefix: "nas/writers/w1", sourcePath: "/data/src", writerID: "w1",
				region: "us-west-2"}
			command := fleetForceSyncCommand(p)
			require.NotContains(t, command, "--kms-key-id", "a keyless agent's command passes no key")
			require.NotContains(t, command, "--encrypt-manifest")

			res := resolvePreviousManifest(p, func() (*manifest.Manifest, error) { return nil, tc.err })
			require.Error(t, res.err)
			msg := res.err.Error()
			t.Log(msg)
			assert.Contains(t, msg, command, "the refusal ends with the cycle's command")
			assert.NotContains(t, msg, "full version under "+key, "it names a key the command doesn't pass")
			assert.NotContains(t, msg, "stays encrypted", "the command stores a plaintext manifest")
			assert.Contains(t, msg, "set s3_config.kms_key_id, and encrypt_manifest, in the config first")
			assert.Contains(t, msg, "as configured now, with no key, the one this refusal names stores it with a "+
				"plaintext manifest")
		})
	}
}

// TestResolvePreviousManifest_DataUnderAKeyS3DidntNameListsNoKey pins #2518
// (#2513 review, N3): a writer's refusal of data stored under a KMS key S3
// names no key ID for said, for an agent run with a config, "if  is a key
// this writer sealed under before a move …, list it in the config's
// trust_manifest_keys", an empty key, against the refusal's own "no key can
// be trusted for it".
func TestResolvePreviousManifest_DataUnderAKeyS3DidntNameListsNoKey(t *testing.T) {
	const next = "arn:aws:kms:us-east-1:111122223333:key/22222222-2222-2222-2222-222222222222"
	k := &manifest.ManifestKeyError{UploadID: "u1", Location: "s3://b/writers/w1/uploads/u1/m", Want: next,
		Writer: next, DataKey: "writers/w1/uploads/u1/files/a", DataUploadID: "u1", TrustIn: configTrustList}
	p := syncRunParams{bucket: "b", prefix: "writers/w1", sourcePath: "/data", writerID: "w1",
		enc: syncEncryption{kmsKeyID: next, encryptManifest: true}}
	res := resolvePreviousManifest(p, func() (*manifest.Manifest, error) { return nil, k })
	require.Error(t, res.err)
	msg := res.err.Error()
	t.Log(msg)
	assert.NotContains(t, msg, "if  is", "an empty key")
	assert.NotContains(t, msg, "list it in the config's trust_manifest_keys")
	assert.Contains(t, msg, "the data is under a KMS key S3 didn't name, so no key listed in the config's "+
		"trust_manifest_keys gets past it")
	assert.Contains(t, msg, fleetForceSyncCommand(p), "the full version is still the way")
}
