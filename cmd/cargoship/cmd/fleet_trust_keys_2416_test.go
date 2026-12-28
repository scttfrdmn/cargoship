package cmd

import (
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoshipconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/launch"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBuildRunPlan_TrustManifestKeys pins #2416's wiring: a config's
// trust_manifest_keys reach each source's trusted keys, as
// --trust-manifest-key's reach them in flag mode (#2363). With a config the
// flag is refused (#2430 review I1), so they are the config's alone, in a
// slice of the plan's own.
func TestBuildRunPlan_TrustManifestKeys(t *testing.T) {
	const cfgKey = "arn:aws:kms:us-east-1:111122223333:key/22222222-2222-2222-2222-222222222222"
	cfg := &launch.GhostShipConfig{ID: "box", S3Config: cargoshipconfig.S3Config{Bucket: "b"},
		WatchPaths: []launch.WatchPath{{Path: "/data/a"}, {Path: "/data/b"}}}
	listed := make([]string, 1, 4) // room to append to, which a source mustn't share
	listed[0] = cfgKey

	for _, tc := range []struct {
		name string
		cfg  []string
		want []string
	}{
		{"the config's", listed, []string{cfgKey}},
		{"none", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg.TrustManifestKeys = tc.cfg
			_, src, _, err := buildRunPlan(cfg, "", false, runDefaults{})
			require.NoError(t, err)
			require.Len(t, src, 2)
			for _, s := range src {
				assert.Equal(t, tc.want, s.trustKeys, s.sourcePath)
			}
			if len(tc.cfg) > 0 {
				src[0].trustKeys = append(src[0].trustKeys, "x")
				assert.Equal(t, []string{cfgKey, "", "", ""}, listed[:cap(listed)], "the config's keys are left as they were")
			}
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
		// #2430 review N4: trusting a key isn't the remedy of a chain judged
		// without the key the writer's alias names.
		{"the writer's alias unresolved", false, &unresolvedAliasError{err: fmt.Errorf("upload u1, the version this "+
			"sync builds on: --kms-key-id alias/fleet is an alias, and it couldn't be resolved: %w", writer)}, false},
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
			// #2430 review I3, N3: an alias re-pointed moves the key with no
			// change to the config, and a --config file isn't signed.
			assert.Contains(t, res.err.Error(), "if "+old+" is a key this writer sealed under before a move to "+next+
				" (a new s3_config.kms_key_id, or the alias it names re-pointed), list it in the config's "+
				"trust_manifest_keys")
			assert.NotContains(t, res.err.Error(), "signed config")
			assert.Contains(t, res.err.Error(), "keep it listed until a full version sealed under "+next+" exists")
		})
	}
}

// TestGhostshipRun_TrustManifestKeyFlagNeedsASingleSource is the #2430
// review's I1. With a config, a local --trust-manifest-key widened the keys
// the config trusts: a cycle under a signed config that lists no old key
// built on a chain sealed under the key the flag named, which the operator
// who signs the configs never listed. A config lists them in
// trust_manifest_keys, as it sets drop_encryption (#1641) and the deletion
// guard (#1632) on each watch path, so the flag is refused with one (exit 2).
func TestGhostshipRun_TrustManifestKeyFlagNeedsASingleSource(t *testing.T) {
	const key = "arn:aws:kms:us-east-1:111122223333:key/11111111-1111-1111-1111-111111111111"
	for _, mode := range [][]string{
		{"--config", filepath.Join(t.TempDir(), "box.yaml")},
		{"--config-url", "s3://b/base", "--public-key", filepath.Join(t.TempDir(), "pub.pem"), "--writer-id", "w1"},
	} {
		t.Run(mode[0], func(t *testing.T) {
			c := newGhostshipRunCmd()
			c.SetOut(io.Discard)
			c.SetErr(io.Discard)
			c.SetArgs(append(mode, "--trust-manifest-key", key, "--once"))
			err := c.Execute()
			require.Error(t, err)
			assert.ErrorIs(t, err, ErrUsage)
			assert.Contains(t, err.Error(), "--trust-manifest-key applies only with SOURCE_DIR S3_URL")
			assert.Contains(t, err.Error(), "trust_manifest_keys")
		})
	}
}

// TestGhostshipRun_TrustManifestKeyHelpSaysItIsForASingleSource is the #2430
// review 2's R4: ghostship run refuses --trust-manifest-key with --config or
// --config-url, but its help, shared with the readers, didn't say so, as
// --allow-empty-source's does. Review 3's N-a: it goes on in lower case
// after the colon, as --allow-empty-source's and --drop-encryption's do.
func TestGhostshipRun_TrustManifestKeyHelpSaysItIsForASingleSource(t *testing.T) {
	f := newGhostshipRunCmd().Flags().Lookup("trust-manifest-key")
	require.NotNil(t, f)
	assert.True(t, strings.HasPrefix(f.Usage, "With SOURCE_DIR S3_URL: trust "), f.Usage)
	assert.Contains(t, f.Usage, "trust_manifest_keys")
	reader := &cobra.Command{}
	addTrustManifestKeyFlag(reader, new(manifestKeys))
	assert.NotContains(t, reader.Flags().Lookup("trust-manifest-key").Usage, "SOURCE_DIR", "the readers' help is unchanged")
}
