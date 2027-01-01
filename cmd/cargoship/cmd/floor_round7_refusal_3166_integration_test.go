//go:build integration

package cmd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// TestDashFleet_AHeartbeatTheFloorRefusedIsShownInFull pins #3166 review
// round 7, rule E: the Fleet view shows a heartbeat refusal in full under
// its table (tui.WriterSummary.Refusal), naming the heartbeat and the
// floor, with the way on from it, as its cell can't.
func TestDashFleet_AHeartbeatTheFloorRefusedIsShownInFull(t *testing.T) {
	e := newUploadEmulator(t)
	key := putV057Heartbeat3166(t, e, "nas", "old")
	ws, err := dashFleet{client: e.s3, bucket: e.bucket, prefix: "nas"}.ListWriters(context.Background())
	require.NoError(t, err)
	w := dashWriter3166(t, ws, "old")
	assert.Contains(t, w.Refusal, "heartbeat s3://"+e.bucket+"/"+key+": "+floor.Message+"; upgrade writer old's "+
		"agent to v0.58.0 or later, and its next heartbeat carries the floor")
}
