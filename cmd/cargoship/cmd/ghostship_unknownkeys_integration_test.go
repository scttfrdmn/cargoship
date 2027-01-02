//go:build integration

package cmd

import (
	"bytes"
	"context"
	"os"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// publishSignedBeforeStrictKeys uploads cfgYAML, with its format floor
// (#3166), for writer with a bound signature made directly, as sign-config did
// before it refused unknown keys (#1306), so the config can carry one.
func (f *fleetPull) publishSignedBeforeStrictKeys(t *testing.T, writer, cfgYAML string) {
	t.Helper()
	cfgYAML = floored(cfgYAML)
	privPEM, err := os.ReadFile(f.priv)
	require.NoError(t, err)
	priv, err := fleet.LoadConfigPrivateKey(privPEM)
	require.NoError(t, err)
	cp := fleet.ControlPrefix(f.base, writer)
	sig, err := fleet.SignBoundConfig(priv, []byte(cfgYAML), writer, fleet.ControlLocation(f.e.bucket, cp)).Marshal()
	require.NoError(t, err)
	for key, data := range map[string][]byte{fleet.ConfigKey(cp): []byte(cfgYAML), fleet.ConfigSigKey(cp): sig} {
		_, err := f.e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(f.e.bucket),
			Key: aws.String(key), Body: bytes.NewReader(data)})
		require.NoError(t, err)
	}
}

// TestGhostshipRun_PulledConfigWithUnknownKeys pins #1306 for a deployed
// fleet: a config signed before sign-config refused unknown keys still
// verifies and runs, with a warning naming each key, so upgrading an agent
// doesn't stop its backups; under --strict the agent refuses it.
func TestGhostshipRun_PulledConfigWithUnknownKeys(t *testing.T) {
	f := newFleetPull(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n"})
	f.publishSignedBeforeStrictKeys(t, "w1", f.config("w1", 1, "track_deletes: true\n", src))

	pullURL := "s3://" + f.e.bucket + "/" + f.base
	out, err := runGhostship(t, "run", "--config-url", pullURL, "--public-key", f.pub,
		"--writer-id", "w1", "--once", "--ignore-budget", "--region", testRegion,
		"--manifest-cache-dir", t.TempDir(), "--strict")
	require.Error(t, err, "run --strict adopted a config with an unknown key:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err))
	assert.Contains(t, err.Error(), "track_deletes")
	assert.Contains(t, err.Error(), "--strict")

	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, "a verified config with an unknown key must still run:\n%s", out)
	assert.Contains(t, out, "track_deletes: unknown key (line 4), ignored")
	st := f.status(t, "w1")
	assert.Equal(t, 1, st.ConfigVersion)
	assert.Equal(t, []string{src}, sourcePaths(st))
}
