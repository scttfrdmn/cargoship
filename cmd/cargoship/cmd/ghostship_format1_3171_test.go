package cmd

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// format1Sidecar is a signature sidecar for body as a release before v0.46.0
// signed it: over the bytes alone, bound to no writer or control prefix.
func format1Sidecar(t *testing.T, priv ed25519.PrivateKey, body string) []byte {
	t.Helper()
	data, err := fleet.ConfigSignature{
		Algorithm: fleet.ConfigSigAlgorithm,
		KeyID:     fleet.ConfigKeyID(priv.Public().(ed25519.PublicKey)),
		Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(body))),
	}.Marshal()
	require.NoError(t, err)
	return data
}

// TestGhostshipValidateConfig_RefusesAFormat1Signature pins #3171: a config
// signed in format 1 is refused, as every agent refuses it, with the way on:
// re-sign it with sign-config --config-url. With --public-key, the signature
// doesn't verify; with --baseline, it is an error against the baseline,
// whether or not the baseline has a sidecar.
func TestGhostshipValidateConfig_RefusesAFormat1Signature(t *testing.T) {
	privPEM, pubPEM, err := fleet.GenerateConfigKeypair()
	require.NoError(t, err)
	priv, err := fleet.LoadConfigPrivateKey(privPEM)
	require.NoError(t, err)
	dir := t.TempDir()
	pub := filepath.Join(dir, "pub.pem")
	require.NoError(t, os.WriteFile(pub, pubPEM, 0o600))
	body := func(v int) string {
		return floored(fmt.Sprintf("id: box-1\nversion: %d\ns3_config:\n  bucket: my-bucket\nwatch_paths:\n  - path: /data\n", v))
	}
	base := filepath.Join(dir, "deployed.yaml")
	require.NoError(t, os.WriteFile(base, []byte(body(5)), 0o600))
	next := filepath.Join(dir, "new.yaml")
	require.NoError(t, os.WriteFile(next, []byte(body(6)), 0o600))
	require.NoError(t, os.WriteFile(next+".sig", format1Sidecar(t, priv, body(6)), 0o600))

	t.Run("with --public-key", func(t *testing.T) {
		out, err := runGhostship(t, "validate-config", next, "--public-key", pub)
		require.Error(t, err, out)
		assert.Equal(t, ExitError, ExitCode(err))
		assert.NotContains(t, out, "SIGNATURE: ok")
		assert.Contains(t, err.Error(), "format 1")
		assert.Contains(t, err.Error(), "cargoship ghostship sign-config --config-url")
	})
	t.Run("with --baseline, the baseline unsigned", func(t *testing.T) {
		out, err := runGhostship(t, "validate-config", next, "--baseline", base)
		require.Error(t, err, out)
		assert.Equal(t, ExitError, ExitCode(err))
		assert.Contains(t, out, "ERROR: signature: ")
		assert.Contains(t, out, "format 1")
		assert.Contains(t, out, "cargoship ghostship sign-config --config-url")
	})
}

// TestRenderFleetTable_UnfinishedIsAPlainCount pins #3171: every heartbeat
// the format floor lets through comes from an agent that counts its
// unfinished uploads, so UNFINISHED is that count, 0 included, not the dash
// an agent before v0.52.0, which didn't report one, got.
func TestRenderFleetTable_UnfinishedIsAPlainCount(t *testing.T) {
	now := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	cmd := NewFleetCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	require.NoError(t, renderFleetTable(cmd, "s3://b/nas", []fleet.WriterStatus{
		{WriterID: "none", UpdatedAt: now.Add(-time.Minute), Sources: []fleet.SourceStatus{{Path: "/d", OK: true}}},
	}, nil, now, fleet.DefaultStaleThreshold))
	lines := strings.Split(out.String(), "\n")
	require.GreaterOrEqual(t, len(lines), 2, out.String())
	row := strings.Fields(lines[1])
	require.GreaterOrEqual(t, len(row), 9, lines[1])
	assert.Equal(t, "0", row[8], "UNFINISHED: %s", lines[1])
}
