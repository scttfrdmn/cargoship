//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// runFleetStatus runs `fleet status TARGET ARGS...` against the emulator and
// returns stdout and stderr apart.
func runFleetStatus(t *testing.T, target string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	c := NewFleetCmd()
	c.SetArgs(append([]string{"status", target, "--region", testRegion}, args...))
	c.SetOut(&out)
	c.SetErr(&errOut)
	c.SilenceUsage, c.SilenceErrors = true, true
	err = c.Execute()
	return out.String(), errOut.String(), err
}

// TestFleetStatus_NoWritersUnderBaseHintsBucketRoot pins #706: an agent run
// with --config-url writes its heartbeat at the bucket root (#958), so
// `fleet status s3://bucket/base` with the URL given to `ghostship init`
// finds nothing. It now says where to look, in the table and, on stderr, with
// --json; at the bucket root itself there is nothing to suggest.
func TestFleetStatus_NoWritersUnderBaseHintsBucketRoot(t *testing.T) {
	e := newUploadEmulator(t)
	require.NoError(t, fleet.WriteStatus(context.Background(), e.s3, e.bucket, "writers/w-cfg", fleet.WriterStatus{
		WriterID: "w-cfg", Hostname: "nas", CargoshipVersion: "0.49.0", ConfigVersion: 3,
		UpdatedAt: time.Now(), Sources: []fleet.SourceStatus{{Path: "/data", OK: true}},
	}, ""))
	root := "s3://" + e.bucket

	out, _, err := runFleetStatus(t, root+"/fleet-base")
	require.NoError(t, err)
	assert.Contains(t, out, "No writers have reported under "+root+"/fleet-base.")
	assert.Contains(t, out, "cargoship fleet status "+root+"\n",
		"an empty base prefix should point at the bucket root, where --config-url agents report:\n%s", out)

	out, errOut, err := runFleetStatus(t, root+"/fleet-base", "--json")
	require.NoError(t, err)
	var rows []any
	require.NoError(t, json.Unmarshal([]byte(out), &rows), "stdout stays JSON: %s", out)
	assert.Empty(t, rows)
	assert.Contains(t, errOut, "cargoship fleet status "+root+"\n", "--json gives the hint on stderr")

	out, _, err = runFleetStatus(t, root)
	require.NoError(t, err)
	assert.Contains(t, out, "w-cfg")
	assert.Contains(t, out, "0.49.0")
	assert.Contains(t, out, "v3")
	assert.NotContains(t, out, "No writers")

	// A bucket root with no writers has no other place to suggest.
	empty := newUploadEmulator(t)
	out, _, err = runFleetStatus(t, "s3://"+empty.bucket)
	require.NoError(t, err)
	assert.Contains(t, out, "No writers have reported")
	assert.NotContains(t, out, "cargoship fleet status", "no hint at the bucket root:\n%s", out)
}

// TestFleetStatus_JSONCarriesVersionAndConfig: --json has each writer's
// cargoship_version and config_version from its heartbeat (#706).
func TestFleetStatus_JSONCarriesVersionAndConfig(t *testing.T) {
	f := newSilentFleet(t)
	require.NoError(t, fleet.WriteStatus(context.Background(), f.e.s3, f.e.bucket, "nas/writers/w1", fleet.WriterStatus{
		WriterID: "w1", Hostname: "h1", CargoshipVersion: "0.48.0", ConfigVersion: 9,
		UpdatedAt: time.Now(), Sources: []fleet.SourceStatus{{Path: "/data", OK: true}},
	}, ""))
	f.put("w-silent", "uploads/20261201-0a0b0c0d/shard-0/chunk-0.tar.zst", "cargoship-test chunk")

	out, err := f.run("status")
	require.NoError(t, err)
	assert.Contains(t, out, "VERSION")
	assert.Contains(t, out, "CONFIG")

	rows := f.statusJSON()
	assert.Equal(t, "0.48.0", rows["w1"]["cargoship_version"])
	assert.Equal(t, float64(9), rows["w1"]["config_version"])
	assert.Equal(t, "missing", rows["w-silent"]["heartbeat"])
	assert.Empty(t, rows["w-silent"]["cargoship_version"], "a writer with no heartbeat has no known version")
}
