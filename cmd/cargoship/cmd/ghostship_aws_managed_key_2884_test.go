package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoshipconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/launch"
)

// cmk2884 is a customer managed key, the one a baseline stores under.
const cmk2884 = "arn:aws:kms:us-west-2:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab"

// TestGhostshipValidateConfig_BaselineMoveToTheAWSManagedKey pins #2884:
// validate-config --baseline --strict passed a config that moved
// s3_config.kms_key_id from a customer managed key to the AWS managed key
// aws/s3, printing only a NOTE about the alias. Every principal in the
// account may use aws/s3 through S3, so with encrypt_manifest off the
// cycles stored what anyone who may read the bucket can read. It is a
// WIDENS-SCOPE line now, so --strict fails, as for a removed key.
func TestGhostshipValidateConfig_BaselineMoveToTheAWSManagedKey(t *testing.T) {
	box := func(version int, kms string) string {
		return fmt.Sprintf("id: nas-1\nversion: %d\ns3_config:\n  bucket: my-bucket\n  kms_key_id: %s\n"+
			"watch_paths:\n  - path: /data\n", version, kms)
	}
	for _, next := range []string{"alias/aws/s3", "arn:aws:kms:us-west-2:111122223333:alias/aws/s3"} {
		t.Run(next, func(t *testing.T) {
			dir := t.TempDir()
			base, nextPath := filepath.Join(dir, "base.yaml"), filepath.Join(dir, "next.yaml")
			require.NoError(t, os.WriteFile(base, []byte(box(1, cmk2884)), 0o600))
			require.NoError(t, os.WriteFile(nextPath, []byte(box(2, next)), 0o600))

			out, err := runGhostship(t, "validate-config", nextPath, "--baseline", base, "--strict")
			require.Error(t, err, "a move to the AWS managed key weakens the encryption, so --strict must fail:\n%s", out)
			assert.Equal(t, ExitError, ExitCode(err))
			assert.Contains(t, out, "WIDENS-SCOPE: s3_config.kms_key_id moved from \""+cmk2884+"\" to \""+next+"\"")
			assert.Contains(t, out, "AWS managed key")
			assert.NotContains(t, out, "OK: config is valid")
		})
	}
}

// TestRefusePulledConfig_RefusesAMoveToTheAWSManagedKey pins #2884 for the
// agent: a pulled config that moves s3_config.kms_key_id from the fleet's
// customer managed key to aws/s3 is refused without allow_scope_expansion,
// as one that drops the key is, and adopted with it.
func TestRefusePulledConfig_RefusesAMoveToTheAWSManagedKey(t *testing.T) {
	mk := func(version int, kms string, allow bool) *adoptedConfig {
		c := &launch.GhostShipConfig{ID: "box", Version: version, AllowScopeExpansion: allow,
			S3Config:   cargoshipconfig.S3Config{Bucket: "b", KMSKeyID: kms},
			WatchPaths: []launch.WatchPath{{Path: "/a"}}}
		return &adoptedConfig{cfg: c, signature: fleet.ConfigSignature{Format: fleet.ConfigSigFormatBound},
			raw: []byte{byte(version)}}
	}
	prev := mk(3, cmk2884, false).reference()

	err := refusePulledConfig(prev, mk(4, "alias/aws/s3", false))
	require.Error(t, err, "a move to the AWS managed key must need allow_scope_expansion")
	assert.Contains(t, err.Error(), "widens scope without allow_scope_expansion")
	assert.Contains(t, err.Error(), "AWS managed key")

	require.NoError(t, refusePulledConfig(prev, mk(4, "alias/aws/s3", true)))
	// A move to another customer managed key is rotation, adopted as before.
	require.NoError(t, refusePulledConfig(prev, mk(4, "alias/fleet-2", false)))
}
