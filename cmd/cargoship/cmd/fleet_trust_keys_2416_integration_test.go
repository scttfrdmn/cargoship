//go:build integration

package cmd

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// keyConfig2416 is writer's config: one watch path, path, backed up with
// encrypt_manifest under key, and trust as its trust_manifest_keys (left out
// when empty).
func (f *fleetPull) keyConfig2416(writer string, version int, key string, trust []string, path string) string {
	return f.keyConfigSealing2416(writer, version, key, trust, path, true)
}

// keyConfigSealing2416 is keyConfig2416 with encrypt_manifest set to seal.
func (f *fleetPull) keyConfigSealing2416(writer string, version int, key string, trust []string, path string,
	seal bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "id: box-%s\nwriter_id: %s\nversion: %d\nencrypt_manifest: %t\n", writer, writer, version, seal)
	if len(trust) > 0 {
		b.WriteString("trust_manifest_keys:\n")
		for _, k := range trust {
			fmt.Fprintf(&b, "  - %s\n", k)
		}
	}
	fmt.Fprintf(&b, "s3_config:\n  bucket: %s\n  kms_key_id: %s\nwatch_paths:\n  - path: %s\n", f.e.bucket, key, path)
	return b.String()
}

// rotation2416 starts writer w1 on a dataset sealed under a key of its own,
// old: a signed config with encrypt_manifest under it, one cycle, one
// version. It returns the keys, old and the one the fleet moves to, and the
// watch path.
func rotation2416(t *testing.T, f *fleetPull) (old, next, src string) {
	t.Helper()
	old, next = f.e.newKey(t), f.e.newKey(t)
	src = writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2416 a\n"})
	f.publish(t, "w1", "w1", f.keyConfig2416("w1", 1, old, nil, src))
	out, err := f.runOnce(t, "w1")
	require.NoError(t, err, out)
	vs := encryptedVersions(t, f.e, "writers/w1")
	require.Len(t, vs, 1)
	require.Equal(t, old, vs[0].Encryption.ManifestKMSKeyID)
	return old, next, src
}

// assertCycleRefused2416 checks that w1's last cycle was refused for the
// version sealed under old, with err the run's error, that the refusal says
// how a signed config trusts old, and that the dataset still has versions
// versions.
func assertCycleRefused2416(t *testing.T, f *fleetPull, err error, out, old string, versions int) {
	t.Helper()
	require.Error(t, err, "a cycle onto a version sealed under the fleet's old key must be refused:\n%s", out)
	assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
	st := f.status(t, "w1")
	require.Len(t, st.Sources, 1)
	assert.False(t, st.Sources[0].OK, "the heartbeat reports the refusal")
	for _, s := range []string{err.Error(), st.Sources[0].LastError} {
		assert.Contains(t, s, "under KMS key "+old)
		assert.Contains(t, s, "list "+old+" in the config's trust_manifest_keys", "the refusal names the config's way past it")
		// #2430 review I1: an agent run with a config refuses the flag.
		assert.NotContains(t, s, "--trust-manifest-key")
	}
	assert.Len(t, encryptedVersions(t, f.e, "writers/w1"), versions, "a refused cycle stores no version")
}

// TestGhostshipRun_ASignedKeyChangeIsRefusedWithoutTheOldKey is #2416's
// repro. Under #2363 a writer builds only on versions sealed under its own
// key, or one it is told to trust, and a fleet agent's key is its signed
// config's s3_config.kms_key_id. A config that moves it to a new key leaves
// the writer's chain sealed under the old one, so every cycle is refused,
// and the config had no way to name the old key: only --trust-manifest-key
// on each agent's command line. The refusal now names the signed config's
// trust_manifest_keys.
func TestGhostshipRun_ASignedKeyChangeIsRefusedWithoutTheOldKey(t *testing.T) {
	f := newFleetPull(t)
	old, next, src := rotation2416(t, f)

	touchFile(t, src, "b.txt", "cargoship-test 2416 b\n", time.Now().Add(-time.Hour))
	f.publish(t, "w1", "w1", f.keyConfig2416("w1", 2, next, nil, src))
	out, err := f.runOnce(t, "w1")
	assertCycleRefused2416(t, f, err, out, old, 1)
	assert.Equal(t, 2, f.status(t, "w1").ConfigVersion, "the config is adopted; its cycle is refused")
}

// TestGhostshipRun_TrustManifestKeysCarriesAFleetAcrossAKeyChange: a signed
// config that moves kms_key_id to a new key and lists the old one in
// trust_manifest_keys builds on the chain sealed under the old one, each
// cycle, under the new key. Each cycle checks the chain again, so a config
// that drops the old key before a full version exists under the new one is
// refused again.
func TestGhostshipRun_TrustManifestKeysCarriesAFleetAcrossAKeyChange(t *testing.T) {
	f := newFleetPull(t)
	old, next, src := rotation2416(t, f)

	touchFile(t, src, "b.txt", "cargoship-test 2416 b\n", time.Now().Add(-time.Hour))
	f.publish(t, "w1", "w1", f.keyConfig2416("w1", 2, next, []string{old}, src))
	out, err := f.runOnce(t, "w1")
	require.NoError(t, err, out)
	vs := encryptedVersions(t, f.e, "writers/w1")
	require.Len(t, vs, 2)
	assert.Equal(t, next, vs[1].Encryption.ManifestKMSKeyID, "the cycle seals under the config's new key")
	assert.Equal(t, vs[0].UploadID, vs[1].PreviousManifestID, "and builds on the version sealed under the old one")
	assert.Equal(t, manifest.SyncTypeIncremental, vs[1].SyncType)
	st := f.status(t, "w1")
	assert.True(t, st.Sources[0].OK)
	// #2430 review N1: the note names the config's list, not a flag nobody
	// passed.
	assert.Contains(t, st.Sources[0].Note, "trusted on request (the config's trust_manifest_keys lists "+old+")",
		"the heartbeat says what the cycle trusted, and what trusted it")

	touchFile(t, src, "c.txt", "cargoship-test 2416 c\n", time.Now().Add(-time.Hour))
	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, "the next cycle builds too:\n%s", out)
	require.Len(t, encryptedVersions(t, f.e, "writers/w1"), 3)

	touchFile(t, src, "d.txt", "cargoship-test 2416 d\n", time.Now().Add(-time.Hour))
	f.publish(t, "w1", "w1", f.keyConfig2416("w1", 3, next, nil, src))
	out, err = f.runOnce(t, "w1")
	assertCycleRefused2416(t, f, err, out, old, 3)
}

// TestGhostshipRun_TrustManifestKeysGoesOnceAFullVersionUnderTheNewKeyExists:
// the runbook's last step. Once the full version the refusal names (sync
// --force, with the new key) is stored, no version the cycles build on is
// sealed under the old key, and a config without trust_manifest_keys builds.
func TestGhostshipRun_TrustManifestKeysGoesOnceAFullVersionUnderTheNewKeyExists(t *testing.T) {
	f := newFleetPull(t)
	old, next, src := rotation2416(t, f)

	touchFile(t, src, "b.txt", "cargoship-test 2416 b\n", time.Now().Add(-time.Hour))
	f.publish(t, "w1", "w1", f.keyConfig2416("w1", 2, next, []string{old}, src))
	out, err := f.runOnce(t, "w1")
	require.NoError(t, err, out)

	out, err = runOut(t, NewSyncCmd(), "--force", src, "s3://"+f.e.bucket, "--writer-id", "w1", "--kms-key-id", next,
		"--encrypt-manifest", "--region", testRegion, "--quiet")
	require.NoError(t, err, out)
	vs := encryptedVersions(t, f.e, "writers/w1")
	require.Len(t, vs, 3)
	full := vs[2]
	require.Equal(t, manifest.SyncTypeFull, full.SyncType)
	require.Empty(t, full.PreviousManifestID)
	require.Equal(t, next, full.Encryption.ManifestKMSKeyID)

	touchFile(t, src, "c.txt", "cargoship-test 2416 c\n", time.Now().Add(-time.Hour))
	f.publish(t, "w1", "w1", f.keyConfig2416("w1", 3, next, nil, src))
	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, "with a full version under the new key, the old one needn't be trusted:\n%s", out)
	vs = encryptedVersions(t, f.e, "writers/w1")
	require.Len(t, vs, 4)
	assert.Equal(t, full.UploadID, vs[3].PreviousManifestID, "the cycle builds on the full version")
	assert.Equal(t, next, vs[3].Encryption.ManifestKMSKeyID)
	assert.True(t, f.status(t, "w1").Sources[0].OK)
}

// TestGhostshipRun_TrustManifestKeysCarriesAFleetThatStartsSealingUnderANewKey
// is the #2430 review's N7, first gap: a fleet whose manifests are plaintext
// under OLD turns on encrypt_manifest under NEW. The version it would seal
// over the plaintext HEAD is judged by the key of the data below it, OLD
// (#2363 review 3), so the cycle is refused, naming the config's list; with
// OLD listed it builds, sealed under NEW.
func TestGhostshipRun_TrustManifestKeysCarriesAFleetThatStartsSealingUnderANewKey(t *testing.T) {
	f := newFleetPull(t)
	old, next := f.e.newKey(t), f.e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2416 review a\n"})
	f.publish(t, "w1", "w1", f.keyConfigSealing2416("w1", 1, old, nil, src, false))
	out, err := f.runOnce(t, "w1")
	require.NoError(t, err, out)
	require.Empty(t, encryptedVersions(t, f.e, "writers/w1"), "a plaintext manifest, under OLD")

	touchFile(t, src, "b.txt", "cargoship-test 2416 review b\n", time.Now().Add(-time.Hour))
	f.publish(t, "w1", "w1", f.keyConfig2416("w1", 2, next, nil, src))
	out, err = f.runOnce(t, "w1")
	assertCycleRefused2416(t, f, err, out, old, 0)

	f.publish(t, "w1", "w1", f.keyConfig2416("w1", 3, next, []string{old}, src))
	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, out)
	vs := encryptedVersions(t, f.e, "writers/w1")
	require.Len(t, vs, 1)
	assert.Equal(t, next, vs[0].Encryption.ManifestKMSKeyID)
	assert.NotEmpty(t, vs[0].PreviousManifestID, "it builds on the plaintext version")
	assert.Contains(t, f.status(t, "w1").Sources[0].Note, "trusted on request (the config's trust_manifest_keys lists "+old+")")
}

// TestGhostshipRun_TrustManifestKeysTakesABareKeyID is the review's N7,
// third gap: an entry may name the key by its key ID, as
// --trust-manifest-key may.
func TestGhostshipRun_TrustManifestKeysTakesABareKeyID(t *testing.T) {
	f := newFleetPull(t)
	old, next, src := rotation2416(t, f)
	_, id, ok := strings.Cut(old, ":key/")
	require.True(t, ok, old)

	touchFile(t, src, "b.txt", "cargoship-test 2416 review b\n", time.Now().Add(-time.Hour))
	f.publish(t, "w1", "w1", f.keyConfig2416("w1", 2, next, []string{id}, src))
	out, err := f.runOnce(t, "w1")
	require.NoError(t, err, out)
	vs := encryptedVersions(t, f.e, "writers/w1")
	require.Len(t, vs, 2)
	assert.Equal(t, vs[0].UploadID, vs[1].PreviousManifestID)
	assert.Contains(t, f.status(t, "w1").Sources[0].Note, "trust_manifest_keys lists "+id)
}

// TestGhostshipRun_APulledConfigListingAnAliasToTrustIsRefused is the
// review's N7, second gap. An alias in trust_manifest_keys names whichever
// key it points at now, the new one after a rotation, so a config listing
// one is refused, even signed: the agent keeps its last-good config, and its
// heartbeat says why.
func TestGhostshipRun_APulledConfigListingAnAliasToTrustIsRefused(t *testing.T) {
	f := newFleetPull(t)
	old, next, src := rotation2416(t, f)

	// sign-config refuses it too, so it's signed as an operator's own tool
	// might sign it.
	f.publishSignedBeforeStrictKeys(t, "w1", f.keyConfig2416("w1", 2, next, []string{"alias/fleet-old"}, src))
	out, err := f.runOnce(t, "w1")
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "refused the pulled config, so this cycle ran the last config this writer adopted "+
		"(version 1)")
	assert.Contains(t, err.Error(), `trust_manifest_keys[0]: "alias/fleet-old" is an alias`)
	st := f.status(t, "w1")
	assert.Equal(t, 1, st.ConfigVersion, "the refused config isn't adopted")
	assert.Contains(t, st.ConfigError, "trust_manifest_keys[0]")
	assert.Contains(t, st.ConfigError, "alias")
	vs := encryptedVersions(t, f.e, "writers/w1")
	require.NotEmpty(t, vs)
	assert.Equal(t, old, vs[len(vs)-1].Encryption.ManifestKMSKeyID, "its cycles stay on the last-good config's key")
}

// TestGhostshipRun_AnAliasRePointedNeedsItsOldTargetListed is the review's
// I3. A config's kms_key_id may be an alias. Re-pointing it moves the fleet
// to a new key with no change to the config, so the refusal said the config
// "moved s3_config.kms_key_id", which it hadn't. It now names either move,
// and listing the alias's old target's ARN carries the fleet across.
func TestGhostshipRun_AnAliasRePointedNeedsItsOldTargetListed(t *testing.T) {
	f := newFleetPull(t)
	ctx := context.Background()
	k1, err := f.e.kms.CreateKey(ctx, &kms.CreateKeyInput{})
	require.NoError(t, err)
	k2, err := f.e.kms.CreateKey(ctx, &kms.CreateKeyInput{})
	require.NoError(t, err)
	old, next := aws.ToString(k1.KeyMetadata.Arn), aws.ToString(k2.KeyMetadata.Arn)
	alias := fmt.Sprintf("alias/cargoship-test-2416-%d", time.Now().UnixNano())
	_, err = f.e.kms.CreateAlias(ctx, &kms.CreateAliasInput{AliasName: aws.String(alias), TargetKeyId: k1.KeyMetadata.KeyId})
	require.NoError(t, err)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2416 review a\n"})
	f.publish(t, "w1", "w1", f.keyConfig2416("w1", 1, alias, nil, src))
	out, err := f.runOnce(t, "w1")
	require.NoError(t, err, out)
	require.Len(t, encryptedVersions(t, f.e, "writers/w1"), 1, "sealed under the alias's target, old")

	_, err = f.e.kms.UpdateAlias(ctx, &kms.UpdateAliasInput{AliasName: aws.String(alias), TargetKeyId: k2.KeyMetadata.KeyId})
	require.NoError(t, err)
	touchFile(t, src, "b.txt", "cargoship-test 2416 review b\n", time.Now().Add(-time.Hour))
	out, err = f.runOnce(t, "w1")
	assertCycleRefused2416(t, f, err, out, old, 1)
	assert.Contains(t, err.Error(), "before a move to "+next+" (a new s3_config.kms_key_id, or the alias it names re-pointed)")
	assert.NotContains(t, err.Error(), "moved s3_config.kms_key_id", "the config didn't change")

	f.publish(t, "w1", "w1", f.keyConfig2416("w1", 2, alias, []string{old}, src))
	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, out)
	vs := encryptedVersions(t, f.e, "writers/w1")
	require.Len(t, vs, 2)
	assert.Equal(t, vs[0].UploadID, vs[1].PreviousManifestID, "it builds on the version sealed under old")
	assert.Contains(t, f.status(t, "w1").Sources[0].Note, "trust_manifest_keys lists "+old)
}

// TestGhostshipRun_AKeylessConfigNamesItsListForAKeyChange is #2430 review
// 2's R1 end to end (review 3's N-b). A config that drops kms_key_id, with
// drop_encryption on its watch path, gives the agent no key of its own, so
// its cycle judges each link of the chain it would leave as a read does: a
// version sealed under the fleet's new key over one under its old key is a
// change of key, trusted only when both keys are. The refusal named
// --trust-manifest-key, which an agent run with a config refuses; it names
// the config's trust_manifest_keys now, and listing both keys lets the
// cycle start its new dataset, its note naming the list.
func TestGhostshipRun_AKeylessConfigNamesItsListForAKeyChange(t *testing.T) {
	f := newFleetPull(t)
	old, next, src := rotation2416(t, f)

	touchFile(t, src, "b.txt", "cargoship-test 2416 b\n", time.Now().Add(-time.Hour))
	f.publish(t, "w1", "w1", f.keyConfig2416("w1", 2, next, []string{old}, src))
	out, err := f.runOnce(t, "w1")
	require.NoError(t, err, out)
	vs := encryptedVersions(t, f.e, "writers/w1")
	require.Len(t, vs, 2)
	require.Equal(t, next, vs[1].Encryption.ManifestKMSKeyID, "the chain moves from the old key to the new one")

	keyless := func(version int, trust ...string) string {
		var b strings.Builder
		// Dropping the key and encrypt_manifest widens what the writer
		// stores in plaintext: the operator says so.
		fmt.Fprintf(&b, "id: box-w1\nwriter_id: w1\nversion: %d\nallow_scope_expansion: true\ntrust_manifest_keys:\n",
			version)
		for _, k := range trust {
			fmt.Fprintf(&b, "  - %s\n", k)
		}
		fmt.Fprintf(&b, "s3_config:\n  bucket: %s\nwatch_paths:\n  - path: %s\n    drop_encryption: true\n", f.e.bucket, src)
		return b.String()
	}
	manifests := func() int {
		n := 0
		for _, k := range f.e.keys(t, "writers/w1") {
			if strings.HasSuffix(k, "/"+manifest.ManifestFileNameGZ) ||
				strings.HasSuffix(k, "/"+manifest.EncryptedManifestFileNameGZ) {
				n++
			}
		}
		return n
	}
	before := manifests()

	touchFile(t, src, "c.txt", "cargoship-test 2416 c\n", time.Now().Add(-time.Hour))
	f.publish(t, "w1", "w1", keyless(3, old))
	out, err = f.runOnce(t, "w1")
	require.Error(t, err, "a change of key is trusted only when both keys are listed:\n%s", out)
	assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
	st := f.status(t, "w1")
	require.Len(t, st.Sources, 1)
	assert.False(t, st.Sources[0].OK, "the heartbeat reports the refusal")
	for _, s := range []string{err.Error(), st.Sources[0].LastError} {
		assert.Contains(t, s, "list "+old+" and "+next+" in the config's trust_manifest_keys")
		assert.NotContains(t, s, "--trust-manifest-key", "an agent run with a config refuses the flag")
	}
	assert.Equal(t, before, manifests(), "a refused cycle stores no version")

	f.publish(t, "w1", "w1", keyless(4, old, next))
	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, "with both keys listed, the cycle starts its new dataset:\n%s", out)
	st = f.status(t, "w1")
	require.Len(t, st.Sources, 1)
	assert.True(t, st.Sources[0].OK)
	assert.Equal(t, before+1, manifests(), "a plaintext full version")
	// #2430 review 4, N-c: of a new dataset, building on nothing.
	fresh := f.e.manifestsUnder(t, "writers/w1")
	require.Len(t, fresh, 1, "the one plaintext manifest is the new dataset's")
	assert.Empty(t, fresh[0].PreviousManifestID, "it builds on no version")
	assert.Equal(t, manifest.SyncTypeFull, fresh[0].SyncType)
	assert.NotEqual(t, vs[1].DatasetID, fresh[0].DatasetID, "a dataset of its own, not the encrypted one")
	assert.Nil(t, fresh[0].Encryption)
	assert.Contains(t, st.Sources[0].Note, "trusted on request (the config's trust_manifest_keys lists "+old+" and "+next+")",
		"the heartbeat says what the cycle trusted, and what trusted it")
	assert.NotContains(t, st.Sources[0].Note, "--trust-manifest-key")
}
