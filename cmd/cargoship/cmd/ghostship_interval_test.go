package cmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// TestGhostshipInit_ComposeLeavesTheIntervalToTheSignedConfig pins #1612.
// The compose file `ghostship init` writes passed --interval 1h, and
// --interval wins over the signed config's scan_interval, so a fleet deployed
// from the bundle cycled hourly whatever scan_interval it was signed with.
func TestGhostshipInit_ComposeLeavesTheIntervalToTheSignedConfig(t *testing.T) {
	keyDir := t.TempDir()
	if out, err := runGhostship(t, "config-keygen", "--out", keyDir); err != nil {
		t.Fatalf("config-keygen: %v\n%s", err, out)
	}
	out := filepath.Join(t.TempDir(), "bundle")
	if o, err := runGhostship(t, "init", "s3://backups/nas", "--writer-id", "lab-nas-1",
		"--public-key", filepath.Join(keyDir, "config-signing-public.pem"), "--out", out); err != nil {
		t.Fatalf("init: %v\n%s", err, o)
	}
	raw, err := os.ReadFile(filepath.Join(out, "compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var compose struct {
		Services map[string]struct {
			Command []string `yaml:"command"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(raw, &compose); err != nil {
		t.Fatalf("compose.yaml is not valid YAML: %v", err)
	}
	args := compose.Services["ghostship"].Command
	if len(args) < 2 || args[0] != "ghostship" || args[1] != "run" {
		t.Fatalf("compose command = %v, want ghostship run ...", args)
	}
	run := newGhostshipRunCmd()
	if err := run.ParseFlags(args[2:]); err != nil {
		t.Fatalf("the compose command doesn't parse: %v", err)
	}
	if run.Flags().Changed("interval") {
		t.Errorf("the compose command sets --interval, which overrides the signed scan_interval:\n%s", raw)
	}
}

// TestGhostshipRunAndFleetMonitor_RefuseANonPositiveInterval pins #1650:
// --interval 0, or a negative one, panicked in time.NewTicker after the first
// cycle ("non-positive interval for NewTicker"), exit 2 with a goroutine dump.
// It is now a usage error, before any AWS call, and so is a fleet monitor
// --threshold that isn't positive.
func TestGhostshipRunAndFleetMonitor_RefuseANonPositiveInterval(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1") // a command that got past the check must not reach AWS
	src := t.TempDir()
	for name, run := range map[string]func() (string, error){
		"ghostship run --interval 0": func() (string, error) {
			return runGhostship(t, "run", src, "s3://b/nas", "--writer-id", "w1", "--ignore-budget", "--interval", "0")
		},
		"ghostship run --interval -1m": func() (string, error) {
			return runGhostship(t, "run", src, "s3://b/nas", "--writer-id", "w1", "--ignore-budget", "--interval=-1m")
		},
		"fleet monitor --interval 0": func() (string, error) {
			return runFleetMonitor(t, "monitor", "s3://b", "--interval", "0")
		},
		"fleet monitor --interval -1m": func() (string, error) {
			return runFleetMonitor(t, "monitor", "s3://b", "--interval=-1m")
		},
		"fleet monitor --threshold 0": func() (string, error) {
			return runFleetMonitor(t, "monitor", "s3://b", "--threshold", "0", "--once")
		},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := run()
			if err == nil {
				t.Fatalf("%s was accepted:\n%s", name, out)
			}
			if code := ExitCode(err); code != ExitUsage {
				t.Errorf("exit code %d, want %d (usage): %v", code, ExitUsage, err)
			}
			if !strings.Contains(err.Error(), "#1650") {
				t.Errorf("error does not explain the interval: %v", err)
			}
		})
	}
}

// TestGhostshipRunAndFleetMonitor_RefuseAnIntervalWithOnce pins #2316. --once
// runs a single cycle or pass, so an --interval given with it was accepted
// and ignored. #1650 (the #1612 review) stopped checking its value under
// --once, so that `--once --interval 0` wasn't refused for a value it doesn't
// use. Such a flag is now refused for being given at all, exit 2, as other
// flags that would be ignored are (#1632, #2208). fleet monitor's --threshold
// judges the --once pass, so it is still checked
// (TestGhostshipRunAndFleetMonitor_RefuseANonPositiveInterval).
func TestGhostshipRunAndFleetMonitor_RefuseAnIntervalWithOnce(t *testing.T) {
	isolateDataHome(t)
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1") // a command that got past the check fails at its first request
	src := t.TempDir()
	run := func(args ...string) (string, error) {
		if args[0] == "monitor" {
			return runFleetMonitor(t, args...)
		}
		return runGhostship(t, args...)
	}
	agent := []string{"run", src, "s3://b/nas", "--writer-id", "w1", "--ignore-budget", "--once"}
	monitor := []string{"monitor", "s3://b", "--once"}
	for name, args := range map[string][]string{
		"ghostship run --once --interval 15m": append(slices.Clone(agent), "--interval", "15m"),
		"ghostship run --once --interval 0":   append(slices.Clone(agent), "--interval", "0"),
		"fleet monitor --once --interval 15m": append(slices.Clone(monitor), "--interval", "15m"),
		"fleet monitor --once --interval 0":   append(slices.Clone(monitor), "--interval", "0"),
	} {
		t.Run(name, func(t *testing.T) {
			out, err := run(args...)
			if err == nil {
				t.Fatalf("%s was accepted:\n%s", name, out)
			}
			if code := ExitCode(err); code != ExitUsage {
				t.Errorf("exit code %d, want %d (usage): %v", code, ExitUsage, err)
			}
			if !strings.Contains(err.Error(), "--interval applies only without --once") || !strings.Contains(err.Error(), "#2316") {
				t.Errorf("the error doesn't say --interval is for runs without --once: %v", err)
			}
		})
	}
	// --once without --interval is still accepted.
	for name, args := range map[string][]string{"ghostship run --once": agent, "fleet monitor --once": monitor} {
		t.Run(name, func(t *testing.T) {
			if _, err := run(args...); err != nil && strings.Contains(err.Error(), "without --once") {
				t.Errorf("%s was refused for an --interval it wasn't given: %v", name, err)
			}
		})
	}
}

// TestGhostshipRun_AnIntervalBelowTheFloorIsRaised pins round E of the
// #1612 review. The first cut refused a positive --interval under the 1m
// floor, exit 2, so an agent deployed with --interval 30s from a v0.51
// compose file (or 10s on a test fleet) stopped starting, which under
// `restart: unless-stopped` is a crash loop. It runs every minute instead,
// and says so; only a --interval at zero or below is refused.
func TestGhostshipRun_AnIntervalBelowTheFloorIsRaised(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1") // its cycles fail at their first request
	out, err := runGhostshipUntilStarted(t, "run", t.TempDir(), "s3://b/nas", "--writer-id", "w1",
		"--ignore-budget", "--interval", "30s")
	if err != nil {
		t.Fatalf("ghostship run --interval 30s was refused: %v\n%s", err, out)
	}
	if !strings.Contains(out, "--interval 30s is below the minimum, 1m0s, so a cycle runs every 1m0s") ||
		!strings.Contains(out, "interval=1m0s") {
		t.Errorf("ghostship run --interval 30s doesn't say it runs every minute:\n%s", out)
	}
}

// TestGhostshipRun_MinIntervalIsForTests pins the #1663 review: the hidden
// --min-interval was reachable in production, and switched the 1m floor off.
// A value below a minute is refused, exit 2, unless the test harness's
// environment variable allows it; one above raises the floor.
func TestGhostshipRun_MinIntervalIsForTests(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1") // the run fails at its first request
	run := func(minInterval string) (string, error) {
		return runGhostship(t, "run", t.TempDir(), "s3://b/nas", "--writer-id", "w1", "--ignore-budget", "--once",
			"--min-interval", minInterval)
	}
	t.Setenv("CARGOSHIP_TEST_SHORT_INTERVALS", "")
	out, err := run("1s")
	if code := ExitCode(err); err == nil || code != ExitUsage || !strings.Contains(err.Error(), "--min-interval") {
		t.Errorf("--min-interval 1s outside a test = %v (exit %d), want a usage error naming it\n%s", err, code, out)
	}
	for _, ok := range []string{"1m", "2h"} {
		if out, err := run(ok); err != nil && strings.Contains(err.Error(), "--min-interval") {
			t.Errorf("--min-interval %s was refused: %v\n%s", ok, err, out)
		}
	}
	allowShortIntervals(t)
	if out, err := run("1s"); err != nil && strings.Contains(err.Error(), "--min-interval") {
		t.Errorf("--min-interval 1s under the test harness was refused: %v\n%s", err, out)
	}
}

// TestFleetMonitor_MinIntervalIsForTests pins the #1663 review for fleet
// monitor's hidden --min-interval (#1664), as ghostship run's: below a
// minute it is refused, exit 2, unless the test harness allows it. And the
// #1664 review: it is checked, and a low --interval raised, before the AWS
// config and the cost manager load, so a profile that can't load doesn't
// hide the usage error.
func TestFleetMonitor_MinIntervalIsForTests(t *testing.T) {
	t.Setenv("CARGOSHIP_TEST_SHORT_INTERVALS", "")
	const noProfile = "cargoship-test-no-such-profile" // the AWS config fails to load
	for _, tc := range []struct{ name, minInterval string }{
		{"below a minute", "1s"},
		{"zero", "0"},
	} {
		out, err := runFleetMonitor(t, "monitor", "s3://b/nas", "--profile", noProfile, "--min-interval", tc.minInterval)
		if code := ExitCode(err); err == nil || code != ExitUsage || !strings.Contains(err.Error(), "--min-interval") {
			t.Errorf("%s: --min-interval %s = %v (exit %d), want a usage error naming it\n%s", tc.name, tc.minInterval, err, code, out)
		}
	}
	out, err := runFleetMonitor(t, "monitor", "s3://b/nas", "--profile", noProfile, "--interval", "1ms")
	if err == nil || !strings.Contains(out, "below the minimum") {
		t.Errorf("--interval 1ms isn't raised before the AWS config loads: %v\n%s", err, out)
	}
	allowShortIntervals(t)
	if out, err := runFleetMonitor(t, "monitor", "s3://b/nas", "--profile", noProfile, "--min-interval", "1s"); err != nil &&
		strings.Contains(err.Error(), "--min-interval") {
		t.Errorf("--min-interval 1s under the test harness was refused: %v\n%s", err, out)
	}
}

// allowShortIntervals lets the test's ghostship run and fleet monitor take a
// --min-interval below a minute (#1663 review).
func allowShortIntervals(t *testing.T) {
	t.Helper()
	t.Setenv("CARGOSHIP_TEST_SHORT_INTERVALS", "1")
}

// TestGhostshipConfigChecks_RefuseABadScanInterval pins #1650 and the #1612
// review for the config key, where a config is checked before it is
// deployed: a scan_interval below zero was ignored (only a positive one is
// used), and one under a minute makes every agent cycle back to back, each
// cycle a pull, a listing and a heartbeat. validate-config and sign-config
// refuse both. An agent that already runs such a config isn't refused it
// (TestGhostshipRun_ConfigWithABadScanIntervalStillRuns).
func TestGhostshipConfigChecks_RefuseABadScanInterval(t *testing.T) {
	keyDir := t.TempDir()
	if out, err := runGhostship(t, "config-keygen", "--out", keyDir); err != nil {
		t.Fatalf("config-keygen: %v\n%s", err, out)
	}
	priv := filepath.Join(keyDir, "config-signing-private.pem")
	for scan, want := range map[string]string{
		"-5m": "scan_interval: scan_interval must be positive, or left out",
		"30s": "scan_interval: scan_interval must be at least 1m0s",
		"1ms": "scan_interval: scan_interval must be at least 1m0s",
	} {
		cfg := writeTypoBox(t, "id: lab1\nversion: 1\ns3_config:\n  bucket: b\nwatch_paths:\n  - path: "+t.TempDir()+
			"\nscan_interval: "+scan+"\n")
		for name, args := range map[string][]string{
			"validate-config": {"validate-config", cfg},
			"sign-config":     {"sign-config", cfg, "--key", priv, "--config-url", "s3://b/nas"},
		} {
			t.Run(name+" "+scan, func(t *testing.T) {
				out, err := runGhostship(t, args...)
				if err == nil {
					t.Fatalf("%s accepted scan_interval: %s:\n%s", name, scan, out)
				}
				if !strings.Contains(out, want) {
					t.Errorf("%s does not say %q: %v\n%s", name, want, err, out)
				}
			})
		}
	}
	// A minute is enough.
	cfg := writeTypoBox(t, "id: lab1\nversion: 1\ns3_config:\n  bucket: b\nwatch_paths:\n  - path: "+t.TempDir()+
		"\nscan_interval: 1m\n")
	if out, err := runGhostship(t, "validate-config", cfg); err != nil {
		t.Errorf("validate-config refused scan_interval: 1m: %v\n%s", err, out)
	}
}

// TestGhostshipRun_ConfigWithABadScanIntervalStillRuns pins the #1612
// review's upgrade case for --config: v0.51 ignored a negative scan_interval,
// so a box can run one. Refusing it at startup left the agent with nothing to
// run, which under `restart: unless-stopped` is a crash loop with no backups
// and no heartbeat. The agent runs the config and says why its scan_interval
// isn't used.
func TestGhostshipRun_ConfigWithABadScanIntervalStillRuns(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1") // the run fails at its first request
	cfg := writeTypoBox(t, "id: lab1\nversion: 1\ns3_config:\n  bucket: b\nwatch_paths:\n  - path: "+t.TempDir()+
		"\nscan_interval: -5m\n")
	out, err := runGhostship(t, "run", "--config", cfg, "--ignore-budget", "--once")
	if err != nil && (ExitCode(err) == ExitUsage || strings.Contains(out, "scan_interval must")) {
		t.Errorf("run --config refused a config with scan_interval: -5m: %v\n%s", err, out)
	}
}

// runGhostshipUntilStarted is runGhostship for `ghostship run` as a daemon:
// it stops the agent once it logs "ghostship started", and returns its output
// and error. One that exits before then returns its error at once. The
// #1663 review: the error is returned whenever it came, unless it is the
// stop's own (context.Canceled), where a fixed 3s run dropped any error
// after it; and an agent that never starts fails the test after 30s.
func runGhostshipUntilStarted(t *testing.T, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := NewGhostshipCmd()
	var out lockedOut
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(ctx) }()
	deadline := time.Now().Add(30 * time.Second)
	for !strings.Contains(out.String(), "ghostship started") {
		select {
		case err := <-done:
			return out.String(), err
		case <-time.After(10 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			cancel()
			err := <-done
			t.Fatalf("the agent never logged \"ghostship started\" (stopped with %v):\n%s", err, out.String())
		}
	}
	cancel()
	err := <-done
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		err = nil
	}
	return out.String(), err
}

// lockedOut is a command's output, written by its goroutines.
type lockedOut struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedOut) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedOut) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// runFleetMonitor executes the fleet command tree with args, returning
// combined output.
func runFleetMonitor(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := NewFleetCmd()
	var out strings.Builder
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	err := cmd.Execute()
	return out.String(), err
}
