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

// NotifyWarnedWriter sends a stale-writer alert, of warning severity, for a
// ghostship fleet writer that checks in and is healthy, but whose last cycle
// warned (#2327): it worked around a problem without failing, such as files
// it left out because they changed while it read them (#1766). Such a writer
// is amber: fleet status shows it HEALTHY yes, with the warning. detail is the
// warning, for each source that has one. It is delivered like
// NotifyStaleWriter's alerts, with a cooldown of its own (#1605).
// StaleSeconds is threshold, what the writer is judged on, so an alarm on
// WriterStaleSeconds that catches an unhealthy writer catches this too.
func (m *Manager) NotifyWarnedWriter(ctx context.Context, writerID, detail string, threshold time.Duration) error {
	alert := &BudgetAlert{
		ID:           fmt.Sprintf("warned-%s-%d", writerID, time.Now().Unix()),
		Timestamp:    time.Now(),
		Type:         AlertTypeStaleWriter,
		Severity:     SeverityWarning,
		ProjectID:    writerID,
		Description:  fmt.Sprintf("writer %q checks in and is healthy, but its last cycle warned: %s", writerID, detail),
		StaleSeconds: threshold.Seconds(),
		Recommendation: "Act on the warning. The next cycle stores files that one left out because they changed while it read " +
			"them, unless they change on every cycle: back those up from a filesystem snapshot. The agent's log has the cycle.",
		condition: conditionWarnedWriter,
	}
	return m.notifier.SendAlert(ctx, alert)
}

// NotifyUnreadableWriter sends a stale-writer alert for a ghostship fleet
// writer whose heartbeat exists but couldn't be read (#2304): the monitor's
// identity has no s3:GetObject on it, or, for a fleet with a KMS key, no
// kms:Decrypt on that key (#1212). Such a writer can't be checked against its
// freshness threshold, so it could die unnoticed. readErr is why the read
// failed. It is delivered like NotifyStaleWriter's alerts, with a cooldown of
// its own (#1605). StaleSeconds is threshold: the writer's age isn't known.
func (m *Manager) NotifyUnreadableWriter(ctx context.Context, writerID string, readErr error, threshold time.Duration) error {
	alert := &BudgetAlert{
		ID:        fmt.Sprintf("unreadable-%s-%d", writerID, time.Now().Unix()),
		Timestamp: time.Now(),
		Type:      AlertTypeStaleWriter,
		Severity:  SeverityCritical,
		ProjectID: writerID,
		Description: fmt.Sprintf("writer %q's heartbeat could not be read, so it can't be checked against the %s threshold: %v",
			writerID, threshold, readErr),
		StaleSeconds: threshold.Seconds(),
		Recommendation: "Give the monitor's identity s3:GetObject on writers/<id>/status.json and, for a fleet with a KMS key, " +
			"kms:Decrypt on that key. Until it can read the heartbeat, a writer that stops isn't noticed.",
		ActionRequired: true,
		condition:      conditionUnreadableWriter,
	}
	return m.notifier.SendAlert(ctx, alert)
}

// NotifyFleetListFailed sends a stale-writer alert when fleet monitor's
// listing of the writers under target fails (#2304), so no writer can be
// checked. listErr is why. Like NotifyEmptyFleet's, the target is carried in
// ProjectID, so the cooldown de-duplicates per fleet, and it has a cooldown of
// its own. StaleSeconds is threshold.
func (m *Manager) NotifyFleetListFailed(ctx context.Context, target string, listErr error, threshold time.Duration) error {
	alert := &BudgetAlert{
		ID:        fmt.Sprintf("list-failed-%d", time.Now().Unix()),
		Timestamp: time.Now(),
		Type:      AlertTypeStaleWriter,
		Severity:  SeverityCritical,
		ProjectID: target,
		Description: fmt.Sprintf("fleet monitor could not list the writers under %s, so none can be checked: %v",
			target, listErr),
		StaleSeconds: threshold.Seconds(),
		Recommendation: "Check the monitor's credentials, region and network: it needs s3:ListBucket on the bucket for the " +
			"writers/ prefix. Until the listing works, no writer that stops is noticed.",
		ActionRequired: true,
		condition:      conditionFleetListFailed,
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
