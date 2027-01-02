package cost

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	smithy "github.com/aws/smithy-go"

	"github.com/scttfrdmn/cargoship/internal/floor"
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
// kms:Decrypt on that key (#1212), or the read failed for another reason,
// such as S3 throttling or the network. Such a writer can't be checked
// against its freshness threshold, so it could die unnoticed, and every
// failure is alerted on. readErr is why the read failed; the IAM and KMS
// advice is given only when it is a refusal (deniedAccess). It is delivered
// like NotifyStaleWriter's alerts, with a cooldown of its own (#1605).
// StaleSeconds is threshold: the writer's age isn't known.
//
// #3166 review round 7: a heartbeat the format floor refused was read, and
// is refused for what wrote it, so its advice is the way on from it: to
// upgrade the writer's agent, for one an agent before v0.58.0 wrote, or
// the monitor's cargoship, for a later release's. It was to check S3's
// health and the monitor's network. Round 8, rule F: the way on is the
// refusal's (floor.WayOn), stated once, in the Recommendation; the
// Description gives the refusal without it (floor.Fact).
func (m *Manager) NotifyUnreadableWriter(ctx context.Context, writerID string, readErr error, threshold time.Duration) error {
	what := fmt.Sprintf("writer %q's heartbeat could not be read, so it can't be checked against the %s threshold: %v",
		writerID, threshold, readErr)
	advice := "Give the monitor's identity s3:GetObject on writers/<id>/status.json and, for a fleet with a KMS key, " +
		"kms:Decrypt on that key."
	if floor.Refused(readErr) { // #3166 review round 10, rule H: no access advice for it
		what = fmt.Sprintf("the format floor refused writer %q's heartbeat, so it can't be checked against the %s "+
			"threshold: %s", writerID, threshold, floor.Fact(readErr))
		advice = "" // each heartbeat refusal gives its way on (fleet's heartbeatFloorRefusal)
		if way := floor.WayOn(readErr); way != "" {
			advice = strings.ToUpper(way[:1]) + way[1:] + "."
		}
	} else if !deniedAccess(readErr) {
		advice = fmt.Sprintf("The read failed with %v, which isn't a permission refusal: check S3's health and the "+
			"monitor's network, and whether it persists across passes.", readErr)
	}
	alert := &BudgetAlert{
		ID:             fmt.Sprintf("unreadable-%s-%d", writerID, time.Now().Unix()),
		Timestamp:      time.Now(),
		Type:           AlertTypeStaleWriter,
		Severity:       SeverityCritical,
		ProjectID:      writerID,
		Description:    what,
		StaleSeconds:   threshold.Seconds(),
		Recommendation: strings.TrimSpace(advice + " Until it can read the heartbeat, a writer that stops isn't noticed."),
		ActionRequired: true,
		condition:      conditionUnreadableWriter,
	}
	return m.notifier.SendAlert(ctx, alert)
}

// NotifyFleetListFailed sends a stale-writer alert when fleet monitor's
// listing of the writers under target fails (#2304), so no writer can be
// checked. listErr is why; the advice names s3:ListBucket only when it is a
// refusal (deniedAccess). Like NotifyEmptyFleet's, the target is carried in
// ProjectID, so the cooldown de-duplicates per fleet, and it has a cooldown
// of its own. StaleSeconds is threshold.
func (m *Manager) NotifyFleetListFailed(ctx context.Context, target string, listErr error, threshold time.Duration) error {
	advice := "Give the monitor's identity s3:ListBucket on the bucket for the writers/ prefix."
	if !deniedAccess(listErr) {
		advice = fmt.Sprintf("The listing failed with %v, which isn't a permission refusal: check the monitor's "+
			"region and network, S3's health, and whether it persists across passes.", listErr)
	}
	alert := &BudgetAlert{
		ID:        fmt.Sprintf("list-failed-%d", time.Now().Unix()),
		Timestamp: time.Now(),
		Type:      AlertTypeStaleWriter,
		Severity:  SeverityCritical,
		ProjectID: target,
		Description: fmt.Sprintf("fleet monitor could not list the writers under %s, so none can be checked: %v",
			target, listErr),
		StaleSeconds:   threshold.Seconds(),
		Recommendation: advice + " Until the listing works, no writer that stops is noticed.",
		ActionRequired: true,
		condition:      conditionFleetListFailed,
	}
	return m.notifier.SendAlert(ctx, alert)
}

// NotifyBudgetCheckFailed sends a stale-writer alert when fleet monitor's
// check of the budgets (MonitorBudgets) fails (#2352): the budget store
// can't be read, a budget can't be checked, or a budget alert failed to
// send. checkErr is why. Until the check works, no budget alert is sent, and
// without --once nothing else would say so. Like NotifyFleetListFailed's,
// the fleet's target is carried in ProjectID, so the cooldown de-duplicates
// per fleet, and it has a cooldown of its own. It goes out through the
// notifier the Manager last loaded, so a store that stops loading doesn't
// silence it. StaleSeconds is threshold, as for the fleet's other alerts, so
// the WriterStaleSeconds alarm that catches them catches this too.
func (m *Manager) NotifyBudgetCheckFailed(ctx context.Context, target string, checkErr error, threshold time.Duration) error {
	alert := &BudgetAlert{
		ID:        fmt.Sprintf("budget-check-failed-%d", time.Now().Unix()),
		Timestamp: time.Now(),
		Type:      AlertTypeStaleWriter,
		Severity:  SeverityCritical,
		ProjectID: target,
		Description: fmt.Sprintf("fleet monitor could not check the budgets, so no budget alert is sent: %v",
			oneLine(checkErr.Error())),
		StaleSeconds: threshold.Seconds(),
		Recommendation: "Check the budget store the monitor uses (cost_control.budget_store_location or " +
			"CARGOSHIP_BUDGET_STORE): that it exists, parses, and that the monitor's identity can read it; and the " +
			"alert channels, if a budget alert failed to send. Until it works, no budget or quota alert is sent.",
		ActionRequired: true,
		condition:      conditionBudgetCheckFailed,
	}
	return m.notifier.SendAlert(ctx, alert)
}

// fleetRecoveryCooldown is the most of a failed listing's or failed budget
// check's alert cooldown that a fleet monitor pass that finds it working
// again leaves: the cooldown ends at most this long after the alert was last
// sent (the #2352 review). Without a recovery it is the whole cooldown
// period, 24h by default. So a new failure after a recovery alerts within
// the hour, and one that fails on alternate passes alerts at most hourly,
// not on each failure: every 5 minutes, at the default interval.
const fleetRecoveryCooldown = time.Hour

// FleetListRecovered shortens the cooldown of target's failed-listing alert
// (NotifyFleetListFailed), for a fleet monitor pass whose listing worked, to
// end at most fleetRecoveryCooldown after the alert was last sent. Its
// cooldown was time-only: a failure, a recovery, then a new failure within
// the cooldown period sent nothing for the new one.
func (m *Manager) FleetListRecovered(target string) {
	m.shortenFleetCondition(target, conditionFleetListFailed)
}

// BudgetCheckRecovered is FleetListRecovered for target's failed budget
// check (NotifyBudgetCheckFailed), on a pass whose budget check worked.
func (m *Manager) BudgetCheckRecovered(target string) {
	m.shortenFleetCondition(target, conditionBudgetCheckFailed)
}

// shortenFleetCondition cuts the cooldowns of target's fleet alerts of
// condition, on every channel, to fleetRecoveryCooldown.
func (m *Manager) shortenFleetCondition(target, condition string) {
	if m.notifier == nil || m.notifier.cooldowns == nil {
		return
	}
	scope := alertScope(&BudgetAlert{Type: AlertTypeStaleWriter, ProjectID: target})
	m.notifier.cooldowns.shorten(scope, AlertTypeStaleWriter, condition, fleetRecoveryCooldown)
}

// deniedAccess reports whether err is AWS refusing a request for want of
// permission (#2304 review): S3's AccessDenied, which is also its answer to a
// GetObject of an SSE-KMS object by a caller without kms:Decrypt on the key,
// or KMS's own AccessDeniedException. It reads the API error's code, so a 503
// SlowDown, a 500, a timeout or a reset connection isn't one, and their alerts
// don't send the operator after a policy that is fine.
func deniedAccess(err error) bool {
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.ErrorCode() {
	case "AccessDenied", "AccessDeniedException":
		return true
	}
	return false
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
