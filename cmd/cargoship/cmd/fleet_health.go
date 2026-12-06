package cmd

import (
	"fmt"
	"strings"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// writerProblems returns why a writer whose heartbeat is fresh is unhealthy
// enough for fleet monitor to alert on (#1420, #1418), and for how long its
// backups have been failing (at least threshold when that is unknown). nil
// means none:
//   - a config_error: its last config pull was refused, so it runs the last
//     config it adopted;
//   - a source with no successful backup for longer than threshold, or with
//     none recorded (an agent records successes only since it started);
//   - a heartbeat that lists no sources;
//   - a clock that ran more than fleet.MaxClockSkew ahead of S3's when it
//     wrote the heartbeat, which makes its own timestamps untrustworthy.
//
// A source that failed its last cycle but succeeded within threshold is not a
// problem yet: fleet monitor logs it as degraded. A writer that cycles less
// often than threshold/2 is given twice its cycle (StaleThreshold, #1612).
func writerProblems(st fleet.WriterStatus, now time.Time, threshold time.Duration) (problems []string, failingFor time.Duration) {
	threshold = st.StaleThreshold(threshold)
	if st.ConfigError != "" {
		problems = append(problems, fmt.Sprintf("its last config pull was refused, so it runs config %s: %s",
			configVersionLabel(st.ConfigVersion), st.ConfigError))
		failingFor = threshold
	}
	if len(st.Sources) == 0 {
		problems = append(problems, "its heartbeat lists no sources")
		failingFor = threshold
	}
	for _, s := range st.Sources {
		if s.OK {
			continue
		}
		switch since := now.Sub(s.LastSuccess); {
		case s.LastSuccess.IsZero():
			problems = append(problems, fmt.Sprintf("source %s is failing, with no successful backup recorded: %s",
				s.Path, orDash(s.LastError)))
			failingFor = max(failingFor, threshold)
		case since > threshold:
			problems = append(problems, fmt.Sprintf("source %s has had no successful backup for %s: %s",
				s.Path, humanizeAge(since), orDash(s.LastError)))
			failingFor = max(failingFor, since)
		}
	}
	if skew := st.ClockSkew(); skew > fleet.MaxClockSkew {
		problems = append(problems, clockSkewProblem(skew))
		failingFor = max(failingFor, threshold)
	}
	return problems, failingFor
}

// healthyWriterWarning is what fleet monitor logs for a healthy writer that
// warned: a source's warning (#1561), its config_warning (#1612), or both.
func healthyWriterWarning(st fleet.WriterStatus) string {
	var ws []string
	if w := firstSourceError(st.Sources); w != "" {
		ws = append(ws, w)
	}
	if st.ConfigWarning != "" {
		ws = append(ws, "config warning: "+st.ConfigWarning)
	}
	return strings.Join(ws, "; ")
}

// clockSkewProblem says that a writer's clock ran skew ahead of S3's (#1418).
func clockSkewProblem(skew time.Duration) string {
	return fmt.Sprintf("its clock is %s ahead of S3's (more than %s), so its updated_at can't be trusted; its age is "+
		"taken from when S3 stored the heartbeat", humanizeAge(skew), fleet.MaxClockSkew)
}

// fleetPass counts what one fleet monitor pass found.
type fleetPass struct {
	// writers is how many writers were found, with or without a heartbeat.
	writers int
	// stale and unhealthy count the writers alerted on: stale ones haven't
	// checked in within the threshold (#630, #1342), and unhealthy ones
	// check in but are failing (#1420).
	stale, unhealthy int
	// empty is set when no writer was found and --allow-empty wasn't given
	// (#1421).
	empty bool
	// alertFailures counts the alerts that failed to send.
	alertFailures int
}

// fleetCheckError is the result of one monitor pass: nil when every writer is
// fresh and healthy, at least one was found, and every alert and budget check
// went through (#1045).
func fleetCheckError(p fleetPass, budgetErr error) error {
	var problems []string
	if p.empty {
		problems = append(problems, "no writers found (pass --allow-empty for a fleet whose agents haven't reported yet)")
	}
	if p.stale > 0 {
		problems = append(problems, fmt.Sprintf("%d of %d writer(s) stale", p.stale, p.writers))
	}
	if p.unhealthy > 0 {
		problems = append(problems, fmt.Sprintf("%d of %d writer(s) unhealthy", p.unhealthy, p.writers))
	}
	if p.alertFailures > 0 {
		problems = append(problems, fmt.Sprintf("%d stale-writer alert(s) failed to send", p.alertFailures))
	}
	if budgetErr != nil {
		problems = append(problems, fmt.Sprintf("budget monitoring failed: %v", budgetErr))
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("fleet check: %s", strings.Join(problems, "; "))
}
