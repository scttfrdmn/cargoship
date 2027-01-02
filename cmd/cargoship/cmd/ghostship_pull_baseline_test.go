package cmd

import (
	"crypto/ed25519"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// baselineFixture is a configPuller over a temp baseline store, with the
// operator key that signs its configs.
type baselineFixture struct {
	p    *configPuller
	priv ed25519.PrivateKey
}

func newBaselineFixture(t *testing.T) *baselineFixture {
	t.Helper()
	priv, pub := fleetKey(t)
	store, err := fleet.NewBaselineStore(filepath.Join(t.TempDir(), "baseline"))
	require.NoError(t, err)
	return &baselineFixture{priv: priv, p: &configPuller{bucket: "b", controlPrefix: fleet.ControlPrefix("nas", "w1"),
		writerID: "w1", pub: pub, store: store}}
}

// save stores raw, signed with key for writer at control, as w1's baseline.
func (f *baselineFixture) save(t *testing.T, version int, raw string, key ed25519.PrivateKey, writer string) {
	t.Helper()
	control := fleet.ControlLocation(f.p.bucket, fleet.ControlPrefix("nas", writer))
	require.NoError(t, f.p.store.Save(fleet.Baseline{Control: control, WriterID: writer, Version: version,
		Config: []byte(raw), Signature: fleet.SignBoundConfig(key, []byte(raw), writer, control)}, f.p.pub))
	if writer != f.p.writerID { // another writer's file, placed where w1's belongs
		require.NoError(t, os.Rename(f.p.store.Path(control, writer), f.path()))
	}
}

func (f *baselineFixture) path() string { return f.p.store.Path(f.p.control(), f.p.writerID) }

// The baselines carry their format floor (#3166).
const (
	baselineV5        = "id: box\nwriter_id: w1\nversion: 5\ns3_config:\n  bucket: b\nwatch_paths:\n  - path: /data\nformat_floor: v0.58\n"
	baselineV5Unknown = "id: box\nwriter_id: w1\nversion: 5\ntrack_deletes: true\ns3_config:\n  bucket: b\nwatch_paths:\n  - path: /data\nformat_floor: v0.58\n"
	baselineV5Invalid = "id: box\nwriter_id: w1\nversion: 5\ns3_config:\n  bucket: b\n  storage_class: BOGUS\nwatch_paths:\n  - path: /data\nformat_floor: v0.58\n"
)

// TestConfigPuller_Baseline pins #1337: a saved baseline that can't run still
// guards the pulled config, and one that records nothing trustworthy refuses
// it. Only no baseline at all is a first start.
func TestConfigPuller_Baseline(t *testing.T) {
	for _, tc := range []struct {
		name   string
		strict bool
		setup  func(t *testing.T, f *baselineFixture)
		// want: "first" (no reference), "runs" (reference and fallback),
		// "guards" (reference only) or "refuses" (an error).
		want string
		// msg must appear in the note ("guards") or the error ("refuses").
		msg []string
	}{
		{"first start", false, func(*testing.T, *baselineFixture) {}, "first", nil},
		{"valid", false, func(t *testing.T, f *baselineFixture) { f.save(t, 5, baselineV5, f.priv, "w1") }, "runs", nil},
		{"unknown key, not strict", false, func(t *testing.T, f *baselineFixture) {
			f.save(t, 5, baselineV5Unknown, f.priv, "w1")
		}, "runs", nil},
		{"unknown key, strict", true, func(t *testing.T, f *baselineFixture) {
			f.save(t, 5, baselineV5Unknown, f.priv, "w1")
		}, "guards", []string{"refusing the last config this writer adopted (version 5, saved in ", "--strict", "track_deletes", "isn't a fallback"}},
		{"fails validation", false, func(t *testing.T, f *baselineFixture) {
			f.save(t, 5, baselineV5Invalid, f.priv, "w1")
		}, "guards", []string{"the last config this writer adopted (version 5, saved in ", "is invalid", "storage_class"}},
		{"rotated signing key", false, func(t *testing.T, f *baselineFixture) {
			key, _ := fleetKey(t)
			f.save(t, 5, baselineV5, key, "w1")
		}, "guards", []string{"the last config this writer adopted (version 5)", "no longer verifies"}},
		{"damaged", false, func(t *testing.T, f *baselineFixture) {
			require.NoError(t, os.MkdirAll(filepath.Dir(f.path()), 0o700))
			require.NoError(t, os.WriteFile(f.path(), []byte("{not json"), 0o600))
		}, "refuses", []string{"parse fleet config baseline", "refusing the pulled config"}},
		{"another writer's", false, func(t *testing.T, f *baselineFixture) {
			f.save(t, 5, baselineV5, f.priv, "w2")
		}, "refuses", []string{`writer "w2"`}},
		{"config that doesn't parse", false, func(t *testing.T, f *baselineFixture) {
			f.save(t, 5, "version: [5\n", f.priv, "w1")
		}, "refuses", []string{"parse config"}},
		{"version that disagrees with its config", false, func(t *testing.T, f *baselineFixture) {
			f.save(t, 9, baselineV5, f.priv, "w1")
		}, "refuses", []string{"(version 9, saved in", "holds a config of version 5"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBaselineFixture(t)
			f.p.strict = tc.strict
			tc.setup(t, f)
			ref, fallback, note, err := f.p.baseline()
			switch tc.want {
			case "first":
				assert.NoError(t, err)
				assert.Nil(t, ref)
				assert.Nil(t, fallback)
				assert.Empty(t, note)
			case "runs":
				require.NoError(t, err)
				require.NotNil(t, ref)
				require.NotNil(t, fallback)
				assert.Empty(t, note)
				assert.Equal(t, 5, ref.cfg.Version)
				assert.True(t, ref.bound)
				for _, w := range fallback.warnings {
					assert.Contains(t, w, "the last config this writer adopted", "a baseline warning names the baseline")
				}
			case "guards":
				require.NoError(t, err)
				require.NotNil(t, ref, "a saved config that can't run must still guard")
				assert.Nil(t, fallback, "a saved config that can't run is no fallback")
				assert.Equal(t, 5, ref.cfg.Version)
				assert.True(t, ref.bound)
				assert.NotContains(t, note, "the config from s3://", "the note blames the baseline, not the pulled config")
				for _, m := range tc.msg {
					assert.Contains(t, note, m)
				}
			case "refuses":
				require.Error(t, err, "a baseline that records nothing trustworthy must refuse the pulled config")
				assert.Nil(t, ref)
				assert.Nil(t, fallback)
				assert.Contains(t, err.Error(), "remove "+f.path())
				for _, m := range tc.msg {
					assert.Contains(t, err.Error(), m)
				}
			}
		})
	}
}

// fleetKey generates an operator signing key: the private key and its public
// key.
func fleetKey(t *testing.T) (ed25519.PrivateKey, ed25519.PublicKey) {
	t.Helper()
	privPEM, pubPEM, err := fleet.GenerateConfigKeypair()
	require.NoError(t, err)
	priv, err := fleet.LoadConfigPrivateKey(privPEM)
	require.NoError(t, err)
	pub, err := fleet.LoadConfigPublicKey(pubPEM)
	require.NoError(t, err)
	return priv, pub
}

// TestConfigPuller_BaselineAfterKeyRotation: after a signing-key rotation the
// saved baseline no longer verifies, so it can't run, but it still refuses a
// rollback, while the same config re-signed with the new key is adopted.
func TestConfigPuller_BaselineAfterKeyRotation(t *testing.T) {
	f := newBaselineFixture(t)
	f.save(t, 5, baselineV5, f.priv, "w1")
	newPriv, newPub := fleetKey(t)
	f.p.pub = newPub

	ref, fallback, note, err := f.p.baseline()
	require.NoError(t, err)
	require.NotNil(t, ref)
	assert.Nil(t, fallback)
	assert.Contains(t, note, "no longer verifies")

	resigned := func(raw string) *adoptedConfig {
		t.Helper()
		a, err := f.p.plan([]byte(raw), fleet.SignBoundConfig(newPriv, []byte(raw), "w1", f.p.control()))
		require.NoError(t, err)
		return a
	}
	assert.NoError(t, refusePulledConfig(ref, resigned(baselineV5)), "the same config re-signed with the new key")
	older := floored("id: box\nwriter_id: w1\nversion: 4\ns3_config:\n  bucket: b\nwatch_paths:\n  - path: /data\n  - path: /etc\n")
	err = refusePulledConfig(ref, resigned(older))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already adopted version 5")
}

// TestConfigPuller_UnsavedRefusal: the refusal of a config whose baseline
// can't be saved says what a restart would check against, and names the
// directory to fix (#1419). The old warning said "an older" config even when
// none was saved, so every start was a first start.
func TestConfigPuller_UnsavedRefusal(t *testing.T) {
	f := newBaselineFixture(t)
	cause := errors.New("permission denied")

	err := f.p.unsavedRefusal(5, nil, cause)
	require.ErrorIs(t, err, cause)
	assert.Contains(t, err.Error(), "refusing config version 5: could not save it as this writer's baseline (permission denied)")
	assert.Contains(t, err.Error(), "with none saved, every start is a first start")
	assert.Contains(t, err.Error(), "Make "+f.p.store.Dir()+" writable")

	f.save(t, 5, baselineV5, f.priv, "w1")
	ref, _, _, bErr := f.p.baseline()
	require.NoError(t, bErr)
	err = f.p.unsavedRefusal(6, ref, cause)
	assert.Contains(t, err.Error(), "refusing config version 6")
	assert.Contains(t, err.Error(), "the last one saved is version 5")
}
