//go:build integration

package cmd

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// keyConfig2416 is writer's config: one watch path, path, backed up with
// encrypt_manifest under key, and trust as its trust_manifest_keys (left out
// when empty).
func (f *fleetPull) keyConfig2416(writer string, version int, key string, trust []string, path string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "id: box-%s\nwriter_id: %s\nversion: %d\nencrypt_manifest: true\n", writer, writer, version)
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
		assert.Contains(t, s, "sealed under KMS key "+old)
		assert.Contains(t, s, "trust_manifest_keys", "the refusal names the signed config's way past it")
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
	assert.Contains(t, st.Sources[0].Note, "trusted on request", "the heartbeat says what the cycle trusted")
	assert.Contains(t, st.Sources[0].Note, old)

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
