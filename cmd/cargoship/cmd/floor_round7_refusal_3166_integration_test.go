//go:build integration

package cmd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/fleet"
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
	require.Error(t, w.Refusal)
	assert.Equal(t, "heartbeat s3://"+e.bucket+"/"+key+": "+floor.Message+"; "+fleet.HeartbeatWayOn, w.Refusal.Error())
}
