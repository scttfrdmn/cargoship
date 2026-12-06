package cost

import (
	"context"
	"fmt"
	"time"
)

// NotifyUnhealthyWriter sends a stale-writer alert for a ghostship fleet
// writer that checks in within its freshness threshold but is unhealthy
// (#1420): a source has had no successful backup for longer than the
// threshold, the writer reports a config_error, or its clock runs ahead of
// S3's (#1418). detail says what is wrong. It is delivered like
// NotifyStaleWriter's alerts, with a cooldown of its own (#1605), so it
// doesn't hold back the writer's stale alert once its host dies. StaleSeconds
// is failingFor, how long the writer's backups have been failing, but at least
// threshold: a fresh heartbeat doesn't make stale backups fresh, and an alarm
// on WriterStaleSeconds must see that.
func (m *Manager) NotifyUnhealthyWriter(ctx context.Context, writerID, detail string, failingFor, threshold time.Duration) error {
	alert := &BudgetAlert{
		ID:             fmt.Sprintf("unhealthy-%s-%d", writerID, time.Now().Unix()),
		Timestamp:      time.Now(),
		Type:           AlertTypeStaleWriter,
		Severity:       SeverityCritical,
		ProjectID:      writerID,
		Description:    fmt.Sprintf("writer %q checks in, but is unhealthy (threshold %s): %s", writerID, threshold, detail),
		StaleSeconds:   max(failingFor, threshold).Seconds(),
		Recommendation: "Check the agent's log for the failing source or the refused config (its paths, permissions, credentials and signed config) and the host's clock. If two agents run as the writer, find the second box running its bundle and stop it.",
		ActionRequired: true,
		condition:      conditionUnhealthyWriter,
	}
	return m.notifier.SendAlert(ctx, alert)
}

// NotifyEmptyFleet sends a stale-writer alert when fleet monitor finds no
// writer at all under target (#1421): usually the wrong URL, such as a prefix
// below the bucket root for agents that report at it (#958). detail says what
// to check. The target is carried in ProjectID, so the cooldown de-duplicates
// per fleet, apart from the writer alerts (#1605). StaleSeconds is threshold.
func (m *Manager) NotifyEmptyFleet(ctx context.Context, target, detail string, threshold time.Duration) error {
	alert := &BudgetAlert{
		ID:             fmt.Sprintf("empty-fleet-%d", time.Now().Unix()),
		Timestamp:      time.Now(),
		Type:           AlertTypeStaleWriter,
		Severity:       SeverityCritical,
		ProjectID:      target,
		Description:    fmt.Sprintf("no fleet writer has reported under %s, so none can be checked: %s", target, detail),
		StaleSeconds:   threshold.Seconds(),
		Recommendation: "Check the monitor's S3 URL. Agents run with --config-url report at the bucket root.",
		ActionRequired: true,
		condition:      conditionEmptyFleet,
	}
	return m.notifier.SendAlert(ctx, alert)
}
