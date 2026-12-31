package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// typoBox is the #1306 repro: exclude_pattern where exclude_patterns was meant,
// and a track_deletes key no config field reads. Both used to be dropped
// silently, so .ssh was backed up although the operator excluded it.
const typoBox = `id: box-1
version: 3
s3_config:
  bucket: my-bucket
watch_paths:
  - path: /data
    exclude_pattern: [".ssh"]
track_deletes: true
`

// writeTypoBox writes body, a fleet config, with its format floor (#3166) to a
// box.yaml and returns its path.
func writeTypoBox(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "box.yaml")
	if err := os.WriteFile(p, []byte(floored(body)), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// assertNamesUnknownKeys checks that out names both unknown keys of typoBox by
// their YAML path and line.
func assertNamesUnknownKeys(t *testing.T, out string) {
	t.Helper()
	for _, want := range []string{
		"watch_paths[0].exclude_pattern", "line 7", "exclude_patterns", // the path, its line, the key meant
		"track_deletes", "line 8",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output does not name %q:\n%s", want, out)
		}
	}
}

// TestGhostshipValidateConfig_StrictRefusesUnknownKeys pins #1306:
// validate-config --strict printed "OK: config is valid" and exited 0 for a
// config whose exclusion was misspelled.
func TestGhostshipValidateConfig_StrictRefusesUnknownKeys(t *testing.T) {
	cfg := writeTypoBox(t, typoBox)

	out, err := runGhostship(t, "validate-config", cfg, "--strict")
	if err == nil {
		t.Fatalf("validate-config --strict accepted unknown keys:\n%s", out)
	}
	if strings.Contains(out, "OK: config is valid") {
		t.Errorf("a config with unknown keys was reported valid:\n%s", out)
	}
	assertNamesUnknownKeys(t, out)

	// Without --strict the keys are reported, as warnings.
	out, err = runGhostship(t, "validate-config", cfg)
	if err != nil {
		t.Fatalf("validate-config without --strict: %v\n%s", err, out)
	}
	if strings.Contains(out, "OK: config is valid") {
		t.Errorf("a config with unknown keys was reported valid:\n%s", out)
	}
	assertNamesUnknownKeys(t, out)
}

// TestGhostshipSignConfig_RefusesUnknownKeys pins #1306: sign-config signed a
// config with unknown keys, so an agent ran a config that didn't do what it
// said.
func TestGhostshipSignConfig_RefusesUnknownKeys(t *testing.T) {
	cfg := writeTypoBox(t, typoBox)
	dir := t.TempDir()
	if out, err := runGhostship(t, "config-keygen", "--out", dir); err != nil {
		t.Fatalf("config-keygen: %v\n%s", err, out)
	}
	priv := filepath.Join(dir, "config-signing-private.pem")

	out, err := runGhostship(t, "sign-config", cfg, "--key", priv, "--config-url", "s3://my-bucket/nas")
	if err == nil {
		t.Fatalf("sign-config signed a config with unknown keys:\n%s", out)
	}
	assertNamesUnknownKeys(t, out)
	if _, statErr := os.Stat(cfg + ".sig"); statErr == nil {
		t.Error("a signature was written for a config with unknown keys")
	}

	// The same config with the keys fixed signs.
	fixed := writeTypoBox(t, strings.NewReplacer("exclude_pattern:", "exclude_patterns:", "track_deletes: true\n", "").Replace(typoBox))
	if out, err := runGhostship(t, "sign-config", fixed, "--key", priv, "--config-url", "s3://my-bucket/nas"); err != nil {
		t.Fatalf("sign-config refused the fixed config: %v\n%s", err, out)
	}
}

// TestGhostshipRunConfig_UnknownKeys pins #1306 for `ghostship run --config`:
// it warns about each unknown key, and --strict refuses the config before any
// AWS call.
func TestGhostshipRunConfig_UnknownKeys(t *testing.T) {
	// No bucket: the run stops at validation, after the unknown-key warnings
	// and before it would reach S3.
	noBucket := writeTypoBox(t, strings.Replace(typoBox, "  bucket: my-bucket\n", "  bucket: \"\"\n", 1))
	out, err := runGhostship(t, "run", "--config", noBucket, "--once", "--ignore-budget")
	if err == nil {
		t.Fatalf("run accepted a config with no bucket:\n%s", out)
	}
	assertNamesUnknownKeys(t, out)

	out, err = runGhostship(t, "run", "--config", writeTypoBox(t, typoBox), "--once", "--ignore-budget", "--strict")
	if err == nil {
		t.Fatalf("run --strict accepted a config with unknown keys:\n%s", out)
	}
	assertNamesUnknownKeys(t, out+err.Error())
	if ExitCode(err) != ExitError {
		t.Errorf("exit code %d, want %d", ExitCode(err), ExitError)
	}
}

// TestConfigPullerPlan_UnknownKeys pins #1306 for pulled configs: a verified
// config with unknown keys (one signed before sign-config refused them) is
// still adopted, with a warning naming each key.
func TestConfigPullerPlan_UnknownKeys(t *testing.T) {
	p := &configPuller{bucket: "my-bucket", controlPrefix: fleet.ControlPrefix("nas", "box-1"), writerID: "box-1",
		defaults: runDefaults{storageClass: "STANDARD", shardCount: 10, shardStrategy: "round-robin"}}
	a, err := p.plan([]byte(floored(typoBox)), fleet.ConfigSignature{})
	if err != nil {
		t.Fatalf("plan refused a verified config with unknown keys: %v", err)
	}
	assertNamesUnknownKeys(t, strings.Join(a.warnings, "\n"))
}

// TestConfigPullerPlan_StrictRefusesUnknownKeys: under run --strict, a pulled
// config with unknown keys is refused, naming each key.
func TestConfigPullerPlan_StrictRefusesUnknownKeys(t *testing.T) {
	p := &configPuller{bucket: "my-bucket", controlPrefix: fleet.ControlPrefix("nas", "box-1"), writerID: "box-1",
		defaults: runDefaults{storageClass: "STANDARD", shardCount: 10, shardStrategy: "round-robin"}, strict: true}
	_, err := p.plan([]byte(floored(typoBox)), fleet.ConfigSignature{})
	if err == nil {
		t.Fatal("plan under --strict adopted a config with unknown keys")
	}
	for _, want := range []string{"--strict", "2 unknown key(s)", "watch_paths[0].exclude_pattern, track_deletes",
		"s3://my-bucket/nas/fleet/box-1/config.yaml"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not name %q: %v", want, err)
		}
	}
	// A config with no unknown keys is adopted under --strict.
	if _, err := p.plan([]byte(floored(minimalValidBox)), fleet.ConfigSignature{}); err != nil {
		t.Errorf("plan under --strict refused a clean config: %v", err)
	}
}

// TestInitConfigYAML_HasNoUnknownKeys keeps the config skeleton `ghostship
// init` writes signable: sign-config refuses a config with an unknown key.
func TestInitConfigYAML_HasNoUnknownKeys(t *testing.T) {
	for _, kms := range []string{"", "arn:aws:kms:us-west-2:123456789012:key/abcd"} {
		_, unknown, err := unmarshalGhostshipConfig([]byte(initConfigYAML("box-1", "my-bucket", "nas", kms)))
		if err != nil {
			t.Fatalf("kms=%q: %v", kms, err)
		}
		for _, k := range unknown {
			t.Errorf("kms=%q: %s", kms, k)
		}
	}
}
