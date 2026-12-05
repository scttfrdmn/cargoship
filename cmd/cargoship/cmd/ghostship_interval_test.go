package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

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

// TestGhostshipRun_RefusesANegativeScanInterval pins #1650 for the config
// key: a scan_interval below zero was ignored (only a positive one is used),
// so the agent cycled on --interval's default, 1h, whatever the config said.
// It is an invalid config.
func TestGhostshipRun_RefusesANegativeScanInterval(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1")
	cfg := writeTypoBox(t, "id: lab1\nversion: 1\ns3_config:\n  bucket: b\nwatch_paths:\n  - path: "+t.TempDir()+
		"\nscan_interval: -5m\n")
	keyDir := t.TempDir()
	if out, err := runGhostship(t, "config-keygen", "--out", keyDir); err != nil {
		t.Fatalf("config-keygen: %v\n%s", err, out)
	}
	priv := filepath.Join(keyDir, "config-signing-private.pem")
	for name, args := range map[string][]string{
		"run --config":    {"run", "--config", cfg, "--ignore-budget", "--once"},
		"validate-config": {"validate-config", cfg},
		"sign-config":     {"sign-config", cfg, "--key", priv, "--config-url", "s3://b/nas"},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := runGhostship(t, args...)
			if err == nil {
				t.Fatalf("%s accepted scan_interval: -5m:\n%s", name, out)
			}
			if !strings.Contains(out, "scan_interval: scan_interval must be positive") {
				t.Errorf("%s does not name scan_interval: %v\n%s", name, err, out)
			}
			if name == "run --config" && ExitCode(err) != ExitUsage {
				t.Errorf("exit code %d, want %d (usage, an invalid config): %v", ExitCode(err), ExitUsage, err)
			}
		})
	}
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
