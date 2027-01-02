package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// inertBox is the #710 repro: include_patterns, min_age and recursive on a
// watch path. Each is accepted, validated and signed, and then ignored:
// ghostship run backs up every file under /data whatever they say. The second
// watch path sets only keys that work.
const inertBox = `id: box-1
version: 3
s3_config:
  bucket: my-bucket
watch_paths:
  - path: /data
    include_patterns: ["*.pdf"]
    min_age: 1h
    recursive: false
  - path: /srv
    exclude_patterns: [".cache"]
`

// inertBoxFixed is inertBox without the three keys.
var inertBoxFixed = strings.NewReplacer(
	"    include_patterns: [\"*.pdf\"]\n", "",
	"    min_age: 1h\n", "",
	"    recursive: false\n", "",
).Replace(inertBox)

// assertNamesInertKeys checks that out names each inert key of inertBox by its
// YAML path and line, and the watch path it is set on, and nothing on the
// second watch path.
func assertNamesInertKeys(t *testing.T, out string) {
	t.Helper()
	for _, want := range []string{
		"watch_paths[0].include_patterns", "line 7",
		"watch_paths[0].min_age", "line 8",
		"watch_paths[0].recursive", "line 9",
		`"/data"`, "#710",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output does not name %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "watch_paths[1]") {
		t.Errorf("output names the second watch path, which sets no unimplemented key:\n%s", out)
	}
}

// TestGhostshipValidateConfig_StrictRefusesInertWatchPathKeys pins #710:
// validate-config --strict printed "OK: config is valid" and exited 0 for a
// config whose include_patterns, min_age and recursive the agent ignores.
func TestGhostshipValidateConfig_StrictRefusesInertWatchPathKeys(t *testing.T) {
	cfg := writeTypoBox(t, inertBox)

	out, err := runGhostship(t, "validate-config", cfg, "--strict")
	if err == nil {
		t.Fatalf("validate-config --strict accepted unimplemented watch-path keys:\n%s", out)
	}
	if code := ExitCode(err); code != ExitError {
		t.Errorf("exit code %d, want %d", code, ExitError)
	}
	if strings.Contains(out, "OK: config is valid") {
		t.Errorf("a config with unimplemented watch-path keys was reported valid:\n%s", out)
	}
	assertNamesInertKeys(t, out+err.Error())

	// Without --strict each key is a warning, and the run still exits 0.
	out, err = runGhostship(t, "validate-config", cfg)
	if err != nil {
		t.Fatalf("validate-config without --strict: %v\n%s", err, out)
	}
	if strings.Contains(out, "OK: config is valid") {
		t.Errorf("a config with unimplemented watch-path keys was reported valid:\n%s", out)
	}
	if !strings.Contains(out, "WARNING: watch_paths[0].include_patterns") {
		t.Errorf("the keys are not reported as warnings:\n%s", out)
	}
	assertNamesInertKeys(t, out)

	// The same config without them is valid, under --strict too.
	if out, err := runGhostship(t, "validate-config", writeTypoBox(t, inertBoxFixed), "--strict"); err != nil ||
		!strings.Contains(out, "OK: config is valid") {
		t.Errorf("the fixed config: err=%v\n%s", err, out)
	}
}

// TestGhostshipSignConfig_RefusesInertWatchPathKeys pins #710: sign-config
// signed a config whose include_patterns, min_age and recursive the agent
// ignores, so the operator signed filtering that never happened.
func TestGhostshipSignConfig_RefusesInertWatchPathKeys(t *testing.T) {
	cfg := writeTypoBox(t, inertBox)
	dir := t.TempDir()
	if out, err := runGhostship(t, "config-keygen", "--out", dir); err != nil {
		t.Fatalf("config-keygen: %v\n%s", err, out)
	}
	priv := filepath.Join(dir, "config-signing-private.pem")

	out, err := runGhostship(t, "sign-config", cfg, "--key", priv, "--config-url", "s3://my-bucket/nas")
	if err == nil {
		t.Fatalf("sign-config signed a config with unimplemented watch-path keys:\n%s", out)
	}
	if code := ExitCode(err); code != ExitError {
		t.Errorf("exit code %d, want %d", code, ExitError)
	}
	assertNamesInertKeys(t, out)
	if !strings.Contains(err.Error(), "3 unimplemented key(s)") {
		t.Errorf("the refusal does not count the keys: %v", err)
	}
	if _, statErr := os.Stat(cfg + ".sig"); statErr == nil {
		t.Error("a signature was written for a config with unimplemented watch-path keys")
	}

	// The same config without the keys signs.
	if out, err := runGhostship(t, "sign-config", writeTypoBox(t, inertBoxFixed), "--key", priv,
		"--config-url", "s3://my-bucket/nas"); err != nil {
		t.Fatalf("sign-config refused the fixed config: %v\n%s", err, out)
	}
}

// TestGhostshipRunConfig_InertWatchPathKeys pins #710 for `ghostship run
// --config`: it warns about each key, as it warns about inert archival_rules,
// and --strict refuses the config before any AWS call.
func TestGhostshipRunConfig_InertWatchPathKeys(t *testing.T) {
	// A config that got past the check must not reach AWS.
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1")

	// No bucket: the run stops at validation, after the warnings and before
	// it would reach S3.
	noBucket := writeTypoBox(t, strings.Replace(inertBox, "  bucket: my-bucket\n", "  bucket: \"\"\n", 1))
	out, err := runGhostship(t, "run", "--config", noBucket, "--once", "--ignore-budget")
	if err == nil {
		t.Fatalf("run accepted a config with no bucket:\n%s", out)
	}
	assertNamesInertKeys(t, out)
	if !strings.Contains(out, "warning: config "+noBucket+": watch_paths[0].min_age") {
		t.Errorf("the keys are not reported as warnings naming the config:\n%s", out)
	}

	out, err = runGhostship(t, "run", "--config", writeTypoBox(t, inertBox), "--once", "--ignore-budget", "--strict")
	if err == nil {
		t.Fatalf("run --strict accepted a config with unimplemented watch-path keys:\n%s", out)
	}
	if !strings.Contains(err.Error(), "--strict") {
		t.Errorf("the refusal does not name --strict: %v", err)
	}
	assertNamesInertKeys(t, out+err.Error())
	if code := ExitCode(err); code != ExitError {
		t.Errorf("exit code %d, want %d", code, ExitError)
	}
}

// TestConfigPullerPlan_InertWatchPathKeys pins #710 for pulled configs: a
// verified config that sets the keys (one signed before sign-config refused
// them) is still adopted, with a warning naming each key; under --strict it
// is refused.
func TestConfigPullerPlan_InertWatchPathKeys(t *testing.T) {
	p := &configPuller{bucket: "my-bucket", controlPrefix: fleet.ControlPrefix("nas", "box-1"), writerID: "box-1",
		defaults: runDefaults{storageClass: "STANDARD", shardCount: 10, shardStrategy: "round-robin"}}
	a, err := p.plan([]byte(floored(inertBox)), fleet.ConfigSignature{})
	if err != nil {
		t.Fatalf("plan refused a verified config with unimplemented watch-path keys: %v", err)
	}
	warnings := strings.Join(a.warnings, "\n")
	assertNamesInertKeys(t, warnings)
	if !strings.Contains(warnings, "s3://my-bucket/nas/fleet/box-1/config.yaml") {
		t.Errorf("the warnings do not name the config:\n%s", warnings)
	}

	p.strict = true
	_, err = p.plan([]byte(floored(inertBox)), fleet.ConfigSignature{})
	if err == nil {
		t.Fatal("plan under --strict adopted a config with unimplemented watch-path keys")
	}
	for _, want := range []string{"--strict", "3 unimplemented key(s)",
		"watch_paths[0].include_patterns, watch_paths[0].min_age, watch_paths[0].recursive",
		"s3://my-bucket/nas/fleet/box-1/config.yaml"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not name %q: %v", want, err)
		}
	}
	if _, err := p.plan([]byte(floored(inertBoxFixed)), fleet.ConfigSignature{}); err != nil {
		t.Errorf("plan under --strict refused the fixed config: %v", err)
	}
}
