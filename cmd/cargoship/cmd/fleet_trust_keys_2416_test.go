package cmd

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoshipconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/launch"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBuildRunPlan_TrustManifestKeys pins #2416's wiring: a config's
// trust_manifest_keys reach each source's trusted keys, beside
// --trust-manifest-key's, as the flag's reach them (#2363).
func TestBuildRunPlan_TrustManifestKeys(t *testing.T) {
	const (
		flagKey = "arn:aws:kms:us-east-1:111122223333:key/11111111-1111-1111-1111-111111111111"
		cfgKey  = "arn:aws:kms:us-east-1:111122223333:key/22222222-2222-2222-2222-222222222222"
	)
	cfg := &launch.GhostShipConfig{ID: "box", S3Config: cargoshipconfig.S3Config{Bucket: "b"},
		TrustManifestKeys: []string{cfgKey}, WatchPaths: []launch.WatchPath{{Path: "/data/a"}, {Path: "/data/b"}}}
	flags := make([]string, 1, 4) // room to append to, which the plan mustn't
	flags[0] = flagKey

	for _, tc := range []struct {
		name  string
		flags []string
		cfg   []string
		want  []string
	}{
		{"the config's", nil, []string{cfgKey}, []string{cfgKey}},
		{"the flag's and the config's", flags, []string{cfgKey}, []string{flagKey, cfgKey}},
		{"the flag's", flags, nil, []string{flagKey}},
		{"none", nil, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg.TrustManifestKeys = tc.cfg
			_, src, _, err := buildRunPlan(cfg, "", runDefaults{trustKeys: tc.flags})
			require.NoError(t, err)
			require.Len(t, src, 2)
			for _, s := range src {
				assert.Equal(t, tc.want, s.trustKeys, s.sourcePath)
			}
			assert.Equal(t, []string{flagKey, "", "", ""}, flags[:cap(flags)], "the flag's keys are left as they were")
		})
	}
}

// TestResolvePreviousManifest_AKeyRefusalNamesTheConfigsWay: a cycle's
// refusal of a version sealed under another key than the writer's own names
// trust_manifest_keys for an agent run with a config (#2416). In flag mode
// the refusal names --trust-manifest-key, as it did; a refusal that isn't a
// writer's names neither way.
func TestResolvePreviousManifest_AKeyRefusalNamesTheConfigsWay(t *testing.T) {
	const (
		old  = "arn:aws:kms:us-east-1:111122223333:key/11111111-1111-1111-1111-111111111111"
		next = "arn:aws:kms:us-east-1:111122223333:key/22222222-2222-2222-2222-222222222222"
	)
	writer := &manifest.ManifestKeyError{UploadID: "u1", Location: "s3://b/writers/w1/uploads/u1/m", Key: old,
		Want: next, Writer: next}
	reader := &manifest.ManifestKeyError{UploadID: "u1", Location: "s3://b/writers/w1/uploads/u1/m", Key: old,
		Want: next}
	for _, tc := range []struct {
		name     string
		flagMode bool
		err      error
		config   bool // the way names trust_manifest_keys
	}{
		{"a config's agent", false, writer, true},
		{"wrapped", false, fmt.Errorf("upload u1, the version this sync builds on: %w", writer), true},
		{"flag mode", true, writer, false},
		{"not a writer's refusal", false, reader, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := syncRunParams{bucket: "b", prefix: "writers/w1", sourcePath: "/data", writerID: "w1",
				enc: syncEncryption{kmsKeyID: next, encryptManifest: true}, guardFlagOptIns: tc.flagMode}
			res := resolvePreviousManifest(p, func() (*manifest.Manifest, error) { return nil, tc.err })
			require.Error(t, res.err)
			assert.ErrorIs(t, res.err, manifest.ErrManifestKeyNotTrusted)
			assert.Contains(t, res.err.Error(), "cargoship sync --force", "the full version is still a way")
			if !tc.config {
				assert.NotContains(t, res.err.Error(), "trust_manifest_keys")
				return
			}
			assert.Contains(t, res.err.Error(), "if "+old+" is this writer's key from before its signed config moved "+
				"s3_config.kms_key_id to "+next+", list it in that config's trust_manifest_keys")
			assert.Contains(t, res.err.Error(), "keep it listed until a full version sealed under "+next+" exists")
		})
	}
}
