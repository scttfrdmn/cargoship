package cmd

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// keylessAgent2513 is an agent run with a config that sets no
// s3_config.kms_key_id and no encrypt_manifest.
func keylessAgent2513() syncRunParams {
	return syncRunParams{bucket: "b", prefix: "nas/writers/w1", sourcePath: "/data/src", writerID: "w1",
		region: "us-west-2"}
}

// keyless2513 is what fleetForceSync says the command of an agent with no key
// stores (#2513 review 2, R1).
const keyless2513 = "It passes no key, as the config sets no s3_config.kms_key_id, so it stores a plaintext " +
	"manifest, the dataset's file names in the clear, and its data under the bucket's default encryption, outside " +
	"any key of the dataset's. To store it encrypted, set s3_config.kms_key_id and `encrypt_manifest: true` in the " +
	"config first"

// TestResolvePreviousManifest_AKeylessAgentIsToldToSetAKeyFirst pins I1 of
// the #2513 review. The Keyless and alias forms of a key refusal reach only
// a writer with no key of its own (manifest's keyOver), so for an agent run
// with a config, one whose config sets no s3_config.kms_key_id. They said the
// command the cycle's refusal ends with stores "a full version under K",
// which "stays encrypted", but that command passes neither --kms-key-id nor
// --encrypt-manifest: it stores one with a plaintext manifest. The refusal
// names no key the command doesn't pass, and says to set one in the config
// first.
//
// #2513 review 2, R1: and its closing line, the one an operator acts on,
// said the command "keeps this source's excludes and encryption". It says
// what the command stores instead.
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
			p := keylessAgent2513()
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
			assert.Contains(t, msg, "To store one encrypted, set s3_config.kms_key_id and `encrypt_manifest: true` in "+
				"the config first")
			// The #2513 review, round 3, N2: the refusal's last words say what
			// the command stores (keyless2513), and nothing before says it too.
			assert.NotContains(t, msg, "As configured now")
			assert.Equal(t, 1, strings.Count(msg, "stores a plaintext manifest"), "said once")
			assert.NotContains(t, msg, "excludes and encryption", "R1: nor does its closing line say it keeps encryption")
			assert.Contains(t, msg, keyless2513)
		})
	}
}

// keyOnly2513 is what fleetForceSync says the command of an agent with a key
// and no encrypt_manifest stores (the #2513 review, round 3, N1).
const keyOnly2513 = "it keeps this source's excludes and encryption. It passes no --encrypt-manifest, as the config " +
	"sets no `encrypt_manifest: true`, so it stores a plaintext manifest, the dataset's file names in the clear, though " +
	"its data is under the source's key. Where the dataset's manifests are encrypted, set `encrypt_manifest: true` in " +
	"the config first"

// TestFleetForceSync_SaysWhatAKeylessAgentsCommandStores pins R1 of the
// #2513 review, round 2: each refusal of an agent cycle that read S3 ends
// with fleetForceSync, which said the `cargoship sync --force` it names
// "keeps this source's excludes and encryption". An agent with no key has
// none to keep: that command passes no --kms-key-id and no
// --encrypt-manifest, and stores a plaintext manifest, the file names in the
// clear, into a dataset whose versions may be encrypted. Each says so, and
// how to store it encrypted; a keyed agent's keeps saying it keeps the
// encryption.
//
// The #2513 review, round 3, N1: an agent with a key and no
// encrypt_manifest keeps its source's encryption, but its command passes no
// --encrypt-manifest either, so over a dataset whose manifests are
// encrypted it stores a plaintext one, the file names in the clear. It says
// so, and how to store it encrypted.
func TestFleetForceSync_SaysWhatAKeylessAgentsCommandStores(t *testing.T) {
	keyed := keylessAgent2513()
	keyed.enc = syncEncryption{kmsKeyID: "arn:aws:kms:us-west-2:111122223333:key/k", encryptManifest: true}
	keyOnly := keylessAgent2513()
	keyOnly.enc = syncEncryption{kmsKeyID: "arn:aws:kms:us-west-2:111122223333:key/k"}
	flagMode := keylessAgent2513()
	flagMode.guardFlagOptIns = true
	keyOnlyFlags := keyOnly
	keyOnlyFlags.guardFlagOptIns = true
	refusals := []struct {
		name string
		of   func(p syncRunParams) string
	}{
		{"a key refusal of a change of key", func(p syncRunParams) string {
			return resolvePreviousManifest(p, func() (*manifest.Manifest, error) {
				return nil, &manifest.ManifestKeyError{UploadID: "v1", Location: "s3://b/nas/writers/w1/uploads/v1/m",
					Key: "arn:aws:kms:us-west-2:111122223333:key/one", Want: "arn:aws:kms:us-west-2:111122223333:key/d",
					Over: "v2", Keyless: true, TrustIn: configTrustList}
			}).err.Error()
		}},
		{"a chain with a version held rooted", func(p syncRunParams) string {
			return resolvePreviousManifest(p, func() (*manifest.Manifest, error) {
				return nil, &rootedChainError{bucket: "b", latest: "v1", role: "the version this cycle builds on",
					uploadID: "v1", prefix: p.prefix, recorded: "b", root: "/" + p.prefix + "/uploads/v1/",
					listErr: errors.New("SlowDown")}
			}).err.Error()
		}},
		{"a previous state that can't be read", func(p syncRunParams) string {
			return resolvePreviousManifest(p, func() (*manifest.Manifest, error) {
				return nil, errors.New("decode manifest: unexpected EOF")
			}).err.Error()
		}},
		{"a version whose data is lost", func(p syncRunParams) string {
			return fleetDataLost(p, &parentDataLostError{bucket: "b", prefix: p.prefix, uploadID: "v1",
				lost: []string{p.prefix + "/uploads/v1/shard-0/chunk-0.tar.zst"}, named: 1}).Error()
		}},
	}
	for _, r := range refusals {
		t.Run(r.name, func(t *testing.T) {
			msg := r.of(keylessAgent2513())
			t.Log(msg)
			assert.Contains(t, msg, fleetForceSyncCommand(keylessAgent2513()))
			assert.NotContains(t, msg, "excludes and encryption", "the command keeps no encryption")
			assert.Contains(t, msg, "Unlike a bare `cargoship sync --force`, it keeps this source's excludes. "+keyless2513)

			msg = r.of(keyed)
			assert.Contains(t, msg, fleetForceSyncCommand(keyed))
			assert.Contains(t, msg, "Unlike a bare `cargoship sync --force`, it keeps this source's excludes and "+
				"encryption", "a keyed agent's keeps its encryption")
			assert.NotContains(t, msg, "It passes no")

			msg = r.of(keyOnly)
			require.Contains(t, fleetForceSyncCommand(keyOnly), "--kms-key-id")
			require.NotContains(t, fleetForceSyncCommand(keyOnly), "--encrypt-manifest")
			assert.Contains(t, msg, fleetForceSyncCommand(keyOnly))
			assert.Contains(t, msg, "Unlike a bare `cargoship sync --force`, "+keyOnly2513, "N1: a key-only agent's")
		})
	}
	msg := fleetForceSync(keyOnlyFlags, "for a full version of the dataset")
	assert.Contains(t, msg, "It passes no --encrypt-manifest, as ghostship run was started without --encrypt-manifest, "+
		"so it stores a plaintext manifest", "N1: an agent in flag mode has no config")
	assert.True(t, strings.HasSuffix(msg, "Where the dataset's manifests are encrypted, start ghostship run with "+
		"--encrypt-manifest first"), msg)
	assert.NotContains(t, msg, "encrypt_manifest: true")
	msg = fleetForceSync(flagMode, "for a full version of the dataset")
	assert.Contains(t, msg, "It passes no key, as ghostship run was started without --kms-key-id, so it stores a "+
		"plaintext manifest", "an agent in flag mode has no config")
	assert.True(t, strings.HasSuffix(msg, "To store it encrypted, start ghostship run with --kms-key-id and "+
		"--encrypt-manifest first"), msg)
	assert.NotContains(t, msg, "s3_config")
}

// TestResolvePreviousManifest_DataUnderAKeyS3DidntNameListsNoKey pins #2518
// (#2513 review, N3): a writer's refusal of data stored under a KMS key S3
// names no key ID for said, for an agent run with a config, "if  is a key
// this writer sealed under before a move …, list it in the config's
// trust_manifest_keys", an empty key, against the refusal's own "no key can
// be trusted for it". #2513 review 2, N-b: it follows "once you know the
// dataset is genuine,", so it leads with what to do.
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
	assert.Contains(t, msg, "once you know the dataset is genuine, check how the object the refusal names is stored "+
		"(aws s3api head-object shows its SSEKMSKeyId): the data is under a KMS key S3 didn't name, so no key listed "+
		"in the config's trust_manifest_keys gets past it")
	assert.Contains(t, msg, fleetForceSyncCommand(p), "the full version is still the way")
}
