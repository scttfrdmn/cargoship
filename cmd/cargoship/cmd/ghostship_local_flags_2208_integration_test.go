//go:build integration

package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGhostshipRun_ConfigFileRefusesAPublicKey is #2208's repro: only the
// --config-url branch read --public-key, so `ghostship run --config FILE
// --public-key X` ran the local config unverified, exit 0, and backed up its
// watch paths, though the key file didn't even exist; whoever passed the key
// believed the config's signature was checked. A --config file isn't signed,
// so the key, and --config-baseline-dir, which only a pulled config has a
// baseline in, are refused there with exit 2, before anything runs.
func TestGhostshipRun_ConfigFileRefusesAPublicKey(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2208\n"})
	never := filepath.Join(t.TempDir(), "never.pem")

	for _, tc := range []struct {
		name, writer string
		args         []string
		want         string
	}{
		{"--public-key", "box1", []string{"--public-key", never}, "--public-key applies only with --config-url"},
		{"--config-baseline-dir", "box2", []string{"--config-baseline-dir", t.TempDir()},
			"--config-baseline-dir applies only with --config-url"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := filepath.Join(t.TempDir(), "box.yaml")
			body := "id: box-2208\nwriter_id: " + tc.writer + "\nversion: 1\ns3_config:\n  bucket: " + e.bucket +
				"\nwatch_paths:\n  - path: " + src + "\n"
			require.NoError(t, os.WriteFile(cfg, []byte(floored(body)), 0o600))
			out, err := runGhostship(t, append([]string{"run", "--config", cfg, "--once", "--ignore-budget",
				"--region", testRegion, "--manifest-cache-dir", t.TempDir()}, tc.args...)...)
			assert.Empty(t, e.keys(t, "writers/"+tc.writer), "nothing may be backed up:\n%s", out)
			require.Error(t, err, "a flag that is never read must be refused:\n%s", out)
			assert.True(t, errors.Is(err, ErrUsage), "exit 2: %v", err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}
