package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// TestGhostshipValidateConfig_BaselineRefusals pins #1354: validate-config
// --baseline reported only a scope widening, so an operator learnt from the
// fleet's config_error that an agent running the baseline refuses a rollback,
// another config under the same version, or a format-1 (unbound) signature,
// which since #3171 every agent refuses, whatever the baseline's is.
func TestGhostshipValidateConfig_BaselineRefusals(t *testing.T) {
	priv, _ := fleetKey(t)
	control := fleet.ControlLocation("my-bucket", fleet.ControlPrefix("nas", "box-1"))
	box := func(version int, extra string) string {
		return floored(fmt.Sprintf("id: box-1\nversion: %d\n%ss3_config:\n  bucket: my-bucket\nwatch_paths:\n  - path: /data\n", version, extra))
	}
	unversioned := floored("id: box-1\ns3_config:\n  bucket: my-bucket\nwatch_paths:\n  - path: /data\n")
	bound := func(body string) []byte {
		data, err := fleet.SignBoundConfig(priv, []byte(body), "box-1", control).Marshal()
		require.NoError(t, err)
		return data
	}
	unbound := func(body string) []byte { return format1Sidecar(t, priv, body) }
	type file struct {
		body string
		sig  func(string) []byte // nil: no sidecar
	}
	for _, tc := range []struct {
		name       string
		base, next file
		want       []string // what the output and error must name; nil: no error
	}{
		{"newer version", file{box(5, ""), nil}, file{box(6, "description: next\n"), nil}, nil},
		{"same config", file{box(5, ""), nil}, file{box(5, ""), nil}, nil},
		{"rollback", file{box(5, ""), nil}, file{box(3, ""), nil},
			[]string{"ERROR: version: version 3 is below the baseline's version 5"}},
		{"unversioned after versioned", file{box(5, ""), nil}, file{unversioned, nil},
			[]string{"ERROR: version: version 0 is below the baseline's version 5"}},
		{"same version, other content", file{box(5, ""), nil}, file{box(5, "description: edited\n"), nil},
			[]string{"ERROR: version: version 5 is the baseline's version, but the content differs",
				"sha256 " + fleet.ConfigDigest([]byte(box(5, "description: edited\n"))),
				"baseline sha256 " + fleet.ConfigDigest([]byte(box(5, "")))}},
		{"unversioned, edited", file{unversioned, nil}, file{unversioned + "description: edited\n", nil},
			[]string{"version 0 is the baseline's version, but the content differs", "version: 1"}},
		{"unbound after bound", file{box(5, ""), bound}, file{box(6, ""), unbound},
			[]string{"ERROR: signature: ", "format 1", "sign-config --config-url"}},
		{"bound after unbound", file{box(5, ""), unbound}, file{box(6, ""), bound}, nil},
		{"unbound, baseline unsigned", file{box(5, ""), nil}, file{box(6, ""), unbound},
			[]string{"ERROR: signature: ", "format 1", "sign-config --config-url"}},
		{"unsigned after bound", file{box(5, ""), bound}, file{box(6, ""), nil}, nil},
		{"rollback and unbound", file{box(5, ""), bound}, file{box(4, ""), unbound},
			[]string{"version 4 is below the baseline's version 5", "format 1", "2 error(s) against the baseline"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(name string, f file) string {
				p := filepath.Join(dir, name)
				require.NoError(t, os.WriteFile(p, []byte(f.body), 0o600))
				if f.sig != nil {
					require.NoError(t, os.WriteFile(p+".sig", f.sig(f.body), 0o600))
				}
				return p
			}
			base, next := write("deployed.yaml", tc.base), write("new.yaml", tc.next)
			out, err := runGhostship(t, "validate-config", next, "--baseline", base)
			if tc.want == nil {
				require.NoError(t, err, out)
				assert.NotContains(t, out, "ERROR")
				return
			}
			require.Error(t, err, "an agent running the baseline refuses this config, so validate-config must fail:\n%s", out)
			assert.Equal(t, ExitError, ExitCode(err))
			all := out + err.Error()
			for _, w := range tc.want {
				assert.Contains(t, all, w)
			}
		})
	}
}

// TestGhostshipValidateConfig_BaselineSignatureUnreadable: a sidecar that is
// named but isn't there is an error, not a skipped check; so is one that is
// there but doesn't parse.
func TestGhostshipValidateConfig_BaselineSignatureUnreadable(t *testing.T) {
	dir := t.TempDir()
	body := floored("id: box-1\nversion: 5\ns3_config:\n  bucket: my-bucket\nwatch_paths:\n  - path: /data\n")
	base, next := filepath.Join(dir, "deployed.yaml"), filepath.Join(dir, "new.yaml")
	require.NoError(t, os.WriteFile(base, []byte(body), 0o600))
	require.NoError(t, os.WriteFile(next, []byte(strings.Replace(body, "version: 5", "version: 6", 1)), 0o600))
	require.NoError(t, os.WriteFile(next+".sig", []byte("{not json"), 0o600))
	out, err := runGhostship(t, "validate-config", next, "--baseline", base)
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), next+".sig")

	missing := filepath.Join(dir, "missing.sig")
	out, err = runGhostship(t, "validate-config", next, "--baseline", base, "--signature", missing)
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), missing)
}

// TestGhostshipValidateConfig_BaselineWithVerifiedSignature: with
// --public-key, a format-1 signature doesn't verify (#3171), so the baseline
// isn't reached.
func TestGhostshipValidateConfig_BaselineWithVerifiedSignature(t *testing.T) {
	privPEM, pubPEM, err := fleet.GenerateConfigKeypair()
	require.NoError(t, err)
	priv, err := fleet.LoadConfigPrivateKey(privPEM)
	require.NoError(t, err)
	dir := t.TempDir()
	pub := filepath.Join(dir, "pub.pem")
	require.NoError(t, os.WriteFile(pub, pubPEM, 0o600))
	control := fleet.ControlLocation("my-bucket", fleet.ControlPrefix("nas", "box-1"))
	body := func(v int) string {
		return floored(fmt.Sprintf("id: box-1\nversion: %d\ns3_config:\n  bucket: my-bucket\nwatch_paths:\n  - path: /data\n", v))
	}
	write := func(name, b string, sig fleet.ConfigSignature) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte(b), 0o600))
		data, err := sig.Marshal()
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(p+".sig", data, 0o600))
		return p
	}
	base := write("deployed.yaml", body(5), fleet.SignBoundConfig(priv, []byte(body(5)), "box-1", control))
	next := filepath.Join(dir, "new.yaml")
	require.NoError(t, os.WriteFile(next, []byte(body(6)), 0o600))
	require.NoError(t, os.WriteFile(next+".sig", format1Sidecar(t, priv, body(6)), 0o600))
	out, err := runGhostship(t, "validate-config", next, "--baseline", base, "--public-key", pub)
	require.Error(t, err, out)
	assert.NotContains(t, out, "SIGNATURE: ok")
	assert.Contains(t, err.Error(), "signature: config signature is format 1")

	// A bound one verifies, and is compared with the baseline.
	next = write("new.yaml", body(4), fleet.SignBoundConfig(priv, []byte(body(4)), "box-1", control))
	out, err = runGhostship(t, "validate-config", next, "--baseline", base, "--public-key", pub)
	require.Error(t, err, out)
	assert.Contains(t, out, `SIGNATURE: ok (bound to writer "box-1"`)
	assert.Contains(t, out, "ERROR: version: version 4 is below the baseline's version 5")
}

// TestGhostshipSignConfig_WarnsWhenUnversioned (#1354): once an agent adopts a
// config with no version, it refuses any other config at version 0 (#1337),
// so sign-config warns. It still signs: an unversioned config is valid.
func TestGhostshipSignConfig_WarnsWhenUnversioned(t *testing.T) {
	privPEM, _, err := fleet.GenerateConfigKeypair()
	require.NoError(t, err)
	for _, tc := range []struct {
		name, version string
		warn          bool
	}{
		{"no version", "", true},
		{"version 0", "version: 0\n", true},
		{"version 1", "version: 1\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			key := filepath.Join(dir, "key.pem")
			require.NoError(t, os.WriteFile(key, privPEM, 0o600))
			cfg := filepath.Join(dir, "box.yaml")
			require.NoError(t, os.WriteFile(cfg, []byte(floored("id: box-1\n"+tc.version+
				"s3_config:\n  bucket: my-bucket\nwatch_paths:\n  - path: /data\n")), 0o600))
			out, err := runGhostship(t, "sign-config", cfg, "--key", key, "--config-url", "s3://my-bucket/nas")
			require.NoError(t, err, "an unversioned config is still signed:\n%s", out)
			_, err = os.Stat(cfg + ".sig")
			require.NoError(t, err)
			if !tc.warn {
				assert.NotContains(t, out, "WARNING")
				return
			}
			for _, want := range []string{"WARNING: version:", "unversioned (version 0)", "refuses any other config at version 0", "version: 1"} {
				assert.Contains(t, out, want)
			}
		})
	}
}
