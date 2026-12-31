package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGhostshipValidateConfig_BaselineKeyMove pins #2612: validate-config
// --baseline --strict passed a config that moves s3_config.kms_key_id, with
// encrypt_manifest, to a key the baseline's versions aren't sealed under,
// and doesn't list the baseline's key in trust_manifest_keys. Every cycle of
// it refuses the chain (#2363), and the operator learnt so from last_error
// after the rollout. It warns now, so --strict fails, naming the old key and
// both ways out.
func TestGhostshipValidateConfig_BaselineKeyMove(t *testing.T) {
	const (
		k1 = "arn:aws:kms:us-west-2:123456789012:key/11111111-1111-1111-1111-111111111111"
		k2 = "arn:aws:kms:us-west-2:123456789012:key/22222222-2222-2222-2222-222222222222"
		k3 = "arn:aws:kms:us-west-2:123456789012:key/33333333-3333-3333-3333-333333333333"
	)
	box := func(version int, kms string, sealed bool, trust ...string) string {
		s := fmt.Sprintf("id: nas-1\nversion: %d\n", version)
		if sealed {
			s += "encrypt_manifest: true\n"
		}
		if len(trust) > 0 {
			s += "trust_manifest_keys:\n"
			for _, k := range trust {
				s += "  - " + k + "\n"
			}
		}
		s += "s3_config:\n  bucket: my-bucket\n"
		if kms != "" {
			s += "  kms_key_id: " + kms + "\n"
		}
		return s + "watch_paths:\n  - path: /data\n"
	}
	for _, tc := range []struct {
		name       string
		base, next string
		warn       bool
		note       bool
	}{
		{"a move with encrypt_manifest", box(1, k1, true), box(2, k2, true), true, false},
		{"encrypt_manifest turned on with a new key over a plaintext baseline", box(1, k1, false), box(2, k2, true), true, false},
		{"the old key trusted", box(1, k1, true), box(2, k2, true, k1), false, false},
		{"the old key trusted by its key ID", box(1, k1, true), box(2, k2, true, "11111111-1111-1111-1111-111111111111"), false, false},
		{"another key trusted", box(1, k1, true), box(2, k2, true, k3), true, false},
		{"the same key", box(1, k1, true), box(2, k1, true), false, false},
		{"the same key by its key ID", box(1, k1, true), box(2, "11111111-1111-1111-1111-111111111111", true), false, false},
		{"a move without encrypt_manifest", box(1, k1, false), box(2, k2, false), false, false},
		{"a key added over none", box(1, "", false), box(2, k2, true), false, false},
		{"from an alias", box(1, "alias/fleet", true), box(2, k2, true), false, true},
		{"to an alias", box(1, k1, true), box(2, "alias/fleet", true), false, true},
		{"the same alias", box(1, "alias/fleet", true), box(2, "alias/fleet", true), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			base, next := filepath.Join(dir, "deployed.yaml"), filepath.Join(dir, "new.yaml")
			require.NoError(t, os.WriteFile(base, []byte(floored(tc.base)), 0o600))
			require.NoError(t, os.WriteFile(next, []byte(floored(tc.next)), 0o600))

			out, err := runGhostship(t, "validate-config", next, "--baseline", base, "--strict")
			if tc.note {
				require.NoError(t, err, "a move it can't judge is a note, not a warning:\n%s", out)
				assert.Contains(t, out, "NOTE: s3_config.kms_key_id: moves from")
				assert.Contains(t, out, "an alias names whichever key it points at")
				return
			}
			if !tc.warn {
				require.NoError(t, err, out)
				assert.NotContains(t, out, "s3_config.kms_key_id")
				return
			}
			require.Error(t, err, "every cycle of this config refuses the baseline's chain, so --strict must fail:\n%s", out)
			assert.Equal(t, ExitError, ExitCode(err))
			assert.Contains(t, out, "WARN: s3_config.kms_key_id: moves from \""+k1+"\", the baseline's key, to \""+k2+"\"")
			assert.Contains(t, out, "List \""+k1+"\" in trust_manifest_keys")
			assert.Contains(t, out, "full version")
			assert.NotContains(t, out, "OK: config is valid")

			// Without --strict, it is a warning: the config is valid.
			out, err = runGhostship(t, "validate-config", next, "--baseline", base)
			require.NoError(t, err, out)
			assert.Contains(t, out, "WARN: s3_config.kms_key_id")
		})
	}
}
