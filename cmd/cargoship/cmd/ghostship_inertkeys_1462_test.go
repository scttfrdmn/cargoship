package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// legacyKeysBox is the #1462 repro: the settings only the legacy ghost-ship
// daemon (pkg/launch) reads. ghostship run reads none of them, and
// validate-config --strict printed "OK: config is valid" and sign-config
// signed the config.
// use_transfer_acceleration is false: true is refused outright (#1493), not
// adopted with a warning; TestConfigPullerPlan_LegacyDaemonKeys pins that.
const legacyKeysBox = `id: box-1
version: 3
s3_config:
  bucket: my-bucket
  use_transfer_acceleration: false
  concurrency: 15
  multipart_threshold: 104857600
  multipart_chunk_size: 16777216
  http_transport: {}
optimization_config:
  enable_bbr: true
max_concurrent_jobs: 8
worker_pool_size: 4
reporting_enabled: true
report_interval: 1m
watch_paths:
  - path: /data
`

// legacyKeyPaths are legacyKeysBox's inert keys, in document order.
var legacyKeyPaths = []string{
	"s3_config.use_transfer_acceleration", "s3_config.concurrency", "s3_config.multipart_threshold",
	"s3_config.multipart_chunk_size", "s3_config.http_transport", "optimization_config",
	"max_concurrent_jobs", "worker_pool_size", "reporting_enabled", "report_interval",
}

// legacyKeysBoxFixed is legacyKeysBox without them.
const legacyKeysBoxFixed = `id: box-1
version: 3
s3_config:
  bucket: my-bucket
watch_paths:
  - path: /data
`

// TestGhostshipValidateConfig_StrictRefusesLegacyDaemonKeys pins #1462 for
// validate-config: each key is named, with its line and #1462, and --strict
// fails.
func TestGhostshipValidateConfig_StrictRefusesLegacyDaemonKeys(t *testing.T) {
	cfg := writeTypoBox(t, legacyKeysBox)
	out, err := runGhostship(t, "validate-config", cfg, "--strict")
	if err == nil {
		t.Fatalf("validate-config --strict accepted keys ghostship run ignores:\n%s", out)
	}
	if strings.Contains(out, "OK: config is valid") {
		t.Errorf("a config with keys ghostship run ignores was reported valid:\n%s", out)
	}
	for i, p := range legacyKeyPaths {
		if !strings.Contains(out, p+": not implemented (line ") {
			t.Errorf("key %d, %s, is not named:\n%s", i, p, out)
		}
	}
	if !strings.Contains(out, "#1462") {
		t.Errorf("the keys don't point at #1462:\n%s", out)
	}
	if out, err := runGhostship(t, "validate-config", writeTypoBox(t, legacyKeysBoxFixed), "--strict"); err != nil {
		t.Errorf("validate-config --strict refused the fixed config: %v\n%s", err, out)
	}
}

// TestGhostshipSignConfig_RefusesLegacyDaemonKeys pins #1462 for sign-config:
// it signed settings no ghostship agent acts on.
func TestGhostshipSignConfig_RefusesLegacyDaemonKeys(t *testing.T) {
	cfg := writeTypoBox(t, legacyKeysBox)
	dir := t.TempDir()
	if out, err := runGhostship(t, "config-keygen", "--out", dir); err != nil {
		t.Fatalf("config-keygen: %v\n%s", err, out)
	}
	priv := filepath.Join(dir, "config-signing-private.pem")

	out, err := runGhostship(t, "sign-config", cfg, "--key", priv, "--config-url", "s3://my-bucket/nas")
	if err == nil {
		t.Fatalf("sign-config signed keys ghostship run ignores:\n%s", out)
	}
	if code := ExitCode(err); code != ExitError {
		t.Errorf("exit code %d, want %d", code, ExitError)
	}
	if !strings.Contains(err.Error(), "10 unimplemented key(s)") {
		t.Errorf("the refusal does not count the keys: %v", err)
	}
	if _, statErr := os.Stat(cfg + ".sig"); statErr == nil {
		t.Error("a signature was written for a config with keys ghostship run ignores")
	}
	if out, err := runGhostship(t, "sign-config", writeTypoBox(t, legacyKeysBoxFixed), "--key", priv,
		"--config-url", "s3://my-bucket/nas"); err != nil {
		t.Fatalf("sign-config refused the fixed config: %v\n%s", err, out)
	}
}

// TestConfigPullerPlan_LegacyDaemonKeys pins #1462 for a pulled config: one
// signed before sign-config refused the keys is still adopted, with a warning
// per key; --strict refuses it.
func TestConfigPullerPlan_LegacyDaemonKeys(t *testing.T) {
	p := &configPuller{bucket: "my-bucket", controlPrefix: fleet.ControlPrefix("nas", "box-1"), writerID: "box-1",
		defaults: runDefaults{storageClass: "STANDARD", shardCount: 10, shardStrategy: "round-robin"}}
	a, err := p.plan([]byte(floored(legacyKeysBox)), fleet.ConfigSignature{})
	if err != nil {
		t.Fatalf("plan refused a verified config: %v", err)
	}
	warnings := strings.Join(a.warnings, "\n")
	for _, k := range legacyKeyPaths {
		if !strings.Contains(warnings, k+": not implemented") {
			t.Errorf("no warning names %s:\n%s", k, warnings)
		}
	}
	// #1493: a legacy config that asked for Transfer Acceleration is refused,
	// not adopted without it.
	accel := strings.Replace(legacyKeysBox, "use_transfer_acceleration: false", "use_transfer_acceleration: true", 1)
	if _, err := p.plan([]byte(floored(accel)), fleet.ConfigSignature{}); err == nil ||
		!strings.Contains(err.Error(), "use_transfer_acceleration is not supported") {
		t.Errorf("plan adopted use_transfer_acceleration: true: %v", err)
	}
	p.strict = true
	if _, err := p.plan([]byte(floored(legacyKeysBox)), fleet.ConfigSignature{}); err == nil ||
		!strings.Contains(err.Error(), "10 unimplemented key(s)") {
		t.Errorf("plan under --strict: %v, want a refusal counting 10 keys", err)
	}
}
