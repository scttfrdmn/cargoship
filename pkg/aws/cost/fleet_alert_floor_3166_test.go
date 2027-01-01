package cost

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
)

// TestFleetAlertAdvice_AHeartbeatTheFloorRefusedGetsTheWayOnFromIt pins
// #3166 review round 7, rule E: fleet monitor alerts on a heartbeat the
// format floor refused as on one it couldn't read, and the alert's advice
// was for a read that failed: to check S3's health and the monitor's
// network. The heartbeat was read, and is refused for what wrote it, so the
// advice is the way on from it: to upgrade the writer's agent, for one an
// agent before v0.58.0 wrote, and cargoship, for a later release's. Neither
// blames S3, the network or the policy.
//
// Review round 8, rule F: the Description held the refusal, way on and
// all, and the Recommendation repeated the way on. The alert states it
// once, in the Recommendation; the Description states the refusal's fact.
// The errors are built as the fleet's reader builds them: floor.CheckJSON
// on the heartbeat, and, for one an agent before v0.58.0 wrote, the way on
// pkg/fleet adds to it.
func TestFleetAlertAdvice_AHeartbeatTheFloorRefusedGetsTheWayOnFromIt(t *testing.T) {
	const obj = "heartbeat s3://b/nas/writers/w1/status.json"
	const belowWay = "upgrade writer w1's agent to v0.58.0 or later, and its next heartbeat carries the floor"
	below := floor.WithWay(floor.CheckJSON(obj, []byte(`{"writer_id":"w1"}`)), belowWay)
	newer := floor.CheckJSON(obj, []byte(`{"format_floor":"v0.59","writer_id":"w1"}`))
	require.ErrorIs(t, below, floor.ErrBelow)
	require.ErrorIs(t, newer, floor.ErrNewer)
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"an agent before v0.58.0's": {below, belowWay},
		"a later release's":         {newer, floor.NewerWayOn},
	} {
		t.Run(name, func(t *testing.T) {
			srv, log := newAlertLog(t)
			mgr := staleWriterWebhookManager(t, srv.URL, time.Hour)
			require.NoError(t, mgr.NotifyUnreadableWriter(context.Background(), "w1", tc.err, time.Hour))

			log.mu.Lock()
			got := append([]BudgetAlert(nil), log.alerts...)
			log.mu.Unlock()
			require.Len(t, got, 1)
			desc, rec := got[0].Description, got[0].Recommendation
			assert.Contains(t, desc, "the format floor refused writer \"w1\"'s heartbeat")
			assert.Contains(t, desc, obj, "the Description names the heartbeat")
			assert.Contains(t, strings.ToLower(rec), tc.want, "the Recommendation gives the way on")
			// Once in the alert, the Description and the Recommendation together.
			floortest.AssertEachWayOnOnce(t, strings.ToLower(desc+"\n"+rec), tc.want, "upgrade")
			for _, not := range []string{"S3's health", "network", "s3:GetObject", "kms:Decrypt"} {
				assert.NotContains(t, desc+rec, not, "the advice of a read that failed")
			}
			assert.Contains(t, rec, "writer that stops", "the advice drops what is at stake")
		})
	}
}
