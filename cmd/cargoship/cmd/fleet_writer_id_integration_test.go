//go:build integration

package cmd

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestFleetStatus_WriterIDComesFromTheKey is #1423's repro: writer_id: B in
// writers/A/status.json made fleet status show two B rows and no A. Now A is
// listed, HEALTHY NO, with why its heartbeat isn't used, and B once.
func TestFleetStatus_WriterIDComesFromTheKey(t *testing.T) {
	e := newUploadEmulator(t)
	ok := []fleet.SourceStatus{{Path: "/data", OK: true, LastSuccess: time.Now()}}
	for key, body := range map[string]string{"A": "B", "B": "B"} {
		require.NoError(t, fleet.WriteStatus(context.Background(), e.s3, e.bucket, pipeline.WriterPrefix("nas", key),
			fleet.WriterStatus{WriterID: body, UpdatedAt: time.Now(), Sources: ok}, ""))
	}

	out, _, err := runFleetStatus(t, "s3://"+e.bucket+"/nas")
	require.NoError(t, err)
	var rows []string
	for _, l := range strings.Split(out, "\n") {
		if f := strings.Fields(l); len(f) > 0 && f[0] != "WRITER" {
			rows = append(rows, f[0])
		}
	}
	assert.ElementsMatch(t, []string{"A", "B"}, rows, "one row per writers/<id>/ key:\n%s", out)
	assert.Contains(t, out, `unusable heartbeat: it names writer "B", not "A"`)
}
