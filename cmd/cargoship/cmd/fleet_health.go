package cmd

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// writerProblems returns why a writer whose heartbeat is fresh is unhealthy
// enough for fleet monitor to alert on (#1420, #1418), and for how long its
// backups have been failing (at least limit when that is unknown). limit is
// the writer's st.StaleThreshold, which the caller computes once, so the
// stale check, this and the alert use one rule (#1663 review). nil means
// none:
//   - a config_error: its last config pull was refused, so it runs the last
//     config it adopted;
//   - a source with no successful backup for longer than limit, or with none
//     recorded (an agent records successes only since it started);
//   - a heartbeat that lists no sources;
//   - a clock that ran more than fleet.MaxClockSkew ahead of S3's when it
//     wrote the heartbeat, which makes its own timestamps untrustworthy.
//
// A source that failed its last cycle but succeeded within limit is not a
// problem yet: fleet monitor logs it as degraded.
func writerProblems(st fleet.WriterStatus, now time.Time, limit time.Duration) (problems []string, failingFor time.Duration) {
	if st.ConfigError != "" {
		problems = append(problems, fmt.Sprintf("its last config pull was refused, so it runs config %s: %s",
			configVersionLabel(st.ConfigVersion), printable(st.ConfigError)))
		failingFor = limit
	}
	if len(st.Sources) == 0 {
		problems = append(problems, "its heartbeat lists no sources")
		failingFor = limit
	}
	for _, s := range st.Sources {
		if s.OK {
			continue
		}
		switch since := now.Sub(s.LastSuccess); {
		case s.LastSuccess.IsZero():
			problems = append(problems, fmt.Sprintf("source %s is failing, with no successful backup recorded: %s",
				printable(s.Path), orDash(printable(s.LastError))))
			failingFor = max(failingFor, limit)
		case since > limit:
			problems = append(problems, fmt.Sprintf("source %s has had no successful backup for %s: %s",
				printable(s.Path), humanizeAge(since), orDash(printable(s.LastError))))
			failingFor = max(failingFor, since)
		}
	}
	if skew := st.ClockSkew(); skew > fleet.MaxClockSkew {
		problems = append(problems, clockSkewProblem(skew))
		failingFor = max(failingFor, limit)
	}
	return problems, failingFor
}

// sourceWarnings is the warning of each source whose last cycle warned
// (#1561), such as one that left files out (#1766), with its path, made
// printable: what fleet monitor alerts on as a warned writer (#2327). nil
// when none warned.
func sourceWarnings(sources []fleet.SourceStatus) []string {
	var ws []string
	for _, s := range sources {
		if s.Warning != "" {
			ws = append(ws, fmt.Sprintf("source %s: %s", printable(s.Path), printable(s.Warning)))
		}
	}
	return ws
}

// healthyWriterWarning is what fleet monitor logs for a writer that warned:
// its sources' warnings (#1561, #2327), its config_warning (#1612), or both.
// Only the sources' are alerted on. A config_warning says why the writer
// doesn't cycle on the interval it was given, and the writer still backs up.
func healthyWriterWarning(st fleet.WriterStatus) string {
	ws := sourceWarnings(st.Sources)
	if st.ConfigWarning != "" {
		ws = append(ws, "config warning: "+printable(st.ConfigWarning))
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
	// writers is how many writers were found, with or without a heartbeat,
	// and with one that couldn't be read.
	writers int
	// stale and unhealthy count the writers alerted on: stale ones haven't
	// checked in within the threshold (#630, #1342), and unhealthy ones
	// check in but are failing (#1420).
	stale, unhealthy int
	// unreadable counts the writers whose heartbeat couldn't be read, which
	// are alerted on too (#2304).
	unreadable int
	// warned counts the writers, checking in and not unhealthy, whose last
	// cycle warned, which are alerted on too (#2327).
	warned int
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
	if p.warned > 0 {
		problems = append(problems, fmt.Sprintf("%d of %d writer(s) warned", p.warned, p.writers))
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

// maxInstanceHistory bounds the instance ids fleet monitor remembers per
// writer.
const maxInstanceHistory = 8

// minMonitorInterval is the shortest --interval fleet monitor checks a fleet
// at; a shorter one is raised to it (#1613 review). --interval 1ms ran each
// pass straight after the last.
const minMonitorInterval = time.Minute

// fleetStopAlertTimeout bounds the rest of a fleet monitor pass whose listing
// completed just before a stop (SIGINT, SIGTERM; #2304 review): its alerts go
// out on a context the stop doesn't cancel, so they aren't dropped, but the
// monitor still exits soon. Docker's default stop timeout is 10s.
const fleetStopAlertTimeout = 10 * time.Second

// instanceTracker holds the instance ids each writer's heartbeat has carried,
// newest last, across one fleet monitor's passes (#1613). An agent draws a
// new instance id each time it starts, so a new one is a restart. An earlier
// one coming back means two agents run as the writer, taking turns writing
// its heartbeat: one bundle on two boxes, which the compose file gives the
// same host name. Each keeps the writer fresh while the other is gone. A
// monitor run with --once makes one pass, so it sees neither.
type instanceTracker struct {
	seen map[string][]string
	// returned is each writer's latest return to an earlier id. The passes
	// after one see the same id again, which is no sign the other agent
	// stopped: its next turn brings its own id back (#1613 review).
	returned map[string]instanceReturn
}

// instanceReturn is a writer's heartbeat going from instance previous back
// to id, one it carried before, seen at at.
type instanceReturn struct {
	previous, id string
	at           time.Time
}

func newInstanceTracker() *instanceTracker {
	return &instanceTracker{seen: map[string][]string{}, returned: map[string]instanceReturn{}}
}

// observe records that writer's heartbeat carries instance id, at now.
// restartedFrom is the id it carried before when id is a new one: a restart.
// problem says two agents run as the writer, from when its heartbeat goes
// back to an earlier id until window after the latest time it did. A
// heartbeat without an id isn't recorded.
func (tr *instanceTracker) observe(writer, id string, now time.Time, window time.Duration) (restartedFrom, problem string) {
	seen := tr.seen[writer]
	if id != "" && (len(seen) == 0 || seen[len(seen)-1] != id) {
		var previous string
		if len(seen) > 0 {
			previous = seen[len(seen)-1]
		}
		if i := slices.Index(seen, id); i >= 0 {
			tr.returned[writer] = instanceReturn{previous: previous, id: id, at: now}
			seen = slices.Delete(seen, i, i+1)
		} else {
			restartedFrom = previous
		}
		seen = append(seen, id)
		if len(seen) > maxInstanceHistory {
			seen = seen[len(seen)-maxInstanceHistory:]
		}
		tr.seen[writer] = seen
	}
	if r, ok := tr.returned[writer]; ok {
		if now.Sub(r.at) <= window {
			return restartedFrom, instanceProblem(r, now)
		}
		delete(tr.returned, writer)
	}
	return restartedFrom, ""
}

// retain forgets every writer not in listed, the writers this pass listed,
// so a long-running monitor doesn't keep each writer it ever saw (#1613
// review).
func (tr *instanceTracker) retain(listed map[string]bool) {
	for w := range tr.seen {
		if !listed[w] {
			delete(tr.seen, w)
		}
	}
	for w := range tr.returned {
		if !listed[w] {
			delete(tr.returned, w)
		}
	}
}

// listedWriters is the writers a fleet listing names: with a heartbeat,
// without a usable one, or with one that can't be read.
func listedWriters(statuses []fleet.WriterStatus, silent []fleet.SilentWriter, unreadable *fleet.UnreadableHeartbeatsError) map[string]bool {
	listed := make(map[string]bool, len(statuses)+len(silent))
	for _, st := range statuses {
		listed[st.WriterID] = true
	}
	for _, s := range silent {
		listed[s.WriterID] = true
	}
	if unreadable != nil {
		for id := range unreadable.Writers {
			listed[id] = true
		}
	}
	return listed
}

// instanceProblem says that a writer's heartbeat went back to an instance id
// it carried before (#1613), and when, if not now.
func instanceProblem(r instanceReturn, now time.Time) string {
	when := ""
	if ago := now.Sub(r.at); ago >= time.Second {
		when = " " + humanizeAge(ago) + " ago"
	}
	return fmt.Sprintf("its heartbeat's instance_id went from %s back to %s%s, which it carried before: two agents are "+
		"running as this writer, taking turns writing its heartbeat, so it looks fresh while either one runs (#1613)",
		shortInstanceID(r.previous), shortInstanceID(r.id), when)
}
