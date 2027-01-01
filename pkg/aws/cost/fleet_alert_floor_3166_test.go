package cost

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// TestFleetAlertAdvice_AHeartbeatTheFloorRefusedGetsTheWayOnFromIt pins
// #3166 review round 7, rule E: fleet monitor alerts on a heartbeat the
// format floor refused as on one it couldn't read, and the alert's advice
// was for a read that failed: to check S3's health and the monitor's
// network. The heartbeat was read, and is refused for what wrote it, so the
// advice is the way on from it: to upgrade the writer's agent, for one an
// agent before v0.58.0 wrote, and the monitor's cargoship, for a later
// release's. Neither blames S3, the network or the policy.
func TestFleetAlertAdvice_AHeartbeatTheFloorRefusedGetsTheWayOnFromIt(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"an agent before v0.58.0's": {fmt.Errorf("heartbeat s3://b/nas/writers/w1/status.json: %w; upgrade writer "+
			"w1's agent to v0.58.0 or later, and its next heartbeat carries the floor", floor.ErrBelow),
			"upgrade writer w1's agent to v0.58.0 or later, and its next heartbeat carries the floor"},
		"a later release's": {fmt.Errorf("heartbeat s3://b/nas/writers/w1/status.json: its format_floor is "+
			"\"v0.59\", not \"v0.58\": %w", floor.ErrNewer), "upgrade the monitor's cargoship, which reads it"},
	} {
		t.Run(name, func(t *testing.T) {
			srv, log := newAlertLog(t)
			mgr := staleWriterWebhookManager(t, srv.URL, time.Hour)
			require.NoError(t, mgr.NotifyUnreadableWriter(context.Background(), "w1", tc.err, time.Hour))

			log.mu.Lock()
			got := append([]BudgetAlert(nil), log.alerts...)
			log.mu.Unlock()
			require.Len(t, got, 1)
			rec := got[0].Recommendation
			assert.Contains(t, rec, "The format floor refused it")
			assert.Contains(t, rec, tc.want, "the way on from it")
			for _, not := range []string{"S3's health", "network", "s3:GetObject", "kms:Decrypt"} {
				assert.NotContains(t, rec, not, "the advice of a read that failed")
			}
			assert.Contains(t, rec, "writer that stops", "the advice drops what is at stake")
		})
	}
}
