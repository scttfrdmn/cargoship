package cmd

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

const minimalValidBox = `id: box-1
version: 7
s3_config:
  bucket: my-bucket
watch_paths:
  - path: /data
`

// runGhostship executes the ghostship command tree with args, returning combined
// stdout+stderr and the error.
func runGhostship(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := NewGhostshipCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestGhostshipConfigSign_VerifyRoundTrip(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "box.yaml")
	if err := os.WriteFile(cfgPath, []byte(floored(minimalValidBox)), 0o644); err != nil {
		t.Fatal(err)
	}

	// keygen
	if _, err := runGhostship(t, "config-keygen", "--out", dir); err != nil {
		t.Fatalf("config-keygen: %v", err)
	}
	priv := filepath.Join(dir, "config-signing-private.pem")
	pub := filepath.Join(dir, "config-signing-public.pem")
	for _, p := range []string{priv, pub} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected key file %s: %v", p, err)
		}
	}

	// keygen must not overwrite existing keys
	if _, err := runGhostship(t, "config-keygen", "--out", dir); err == nil {
		t.Fatal("config-keygen should refuse to overwrite existing keys")
	}

	// sign
	if _, err := runGhostship(t, "sign-config", cfgPath, "--key", priv, "--config-url", "s3://my-bucket/nas"); err != nil {
		t.Fatalf("sign-config: %v", err)
	}
	if _, err := os.Stat(cfgPath + ".sig"); err != nil {
		t.Fatalf("expected signature sidecar: %v", err)
	}

	// validate-config --public-key verifies the good signature
	out, err := runGhostship(t, "validate-config", cfgPath, "--public-key", pub)
	if err != nil {
		t.Fatalf("validate-config with good signature failed: %v\n%s", err, out)
	}
	if !bytes.Contains([]byte(out), []byte("SIGNATURE: ok")) {
		t.Errorf("expected SIGNATURE: ok, got:\n%s", out)
	}
}

func TestGhostshipValidateConfig_TamperedFailsSignature(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "box.yaml")
	if err := os.WriteFile(cfgPath, []byte(floored(minimalValidBox)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGhostship(t, "config-keygen", "--out", dir); err != nil {
		t.Fatal(err)
	}
	priv := filepath.Join(dir, "config-signing-private.pem")
	pub := filepath.Join(dir, "config-signing-public.pem")
	if _, err := runGhostship(t, "sign-config", cfgPath, "--key", priv, "--config-url", "s3://my-bucket/nas"); err != nil {
		t.Fatal(err)
	}

	// Tamper the config after signing (widen scope: add a watch path).
	tampered := floored(minimalValidBox + "  - path: /etc\n")
	if err := os.WriteFile(cfgPath, []byte(tampered), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := runGhostship(t, "validate-config", cfgPath, "--public-key", pub)
	if err == nil {
		t.Fatal("validate-config should fail signature verification on a tampered config")
	}
}

func TestGhostshipSignConfig_RefusesInvalidConfig(t *testing.T) {
	dir := t.TempDir()
	// Missing id + bucket + watch_paths → validation errors.
	cfgPath := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(cfgPath, []byte("name: nope\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGhostship(t, "config-keygen", "--out", dir); err != nil {
		t.Fatal(err)
	}
	priv := filepath.Join(dir, "config-signing-private.pem")

	_, err := runGhostship(t, "sign-config", cfgPath, "--key", priv, "--config-url", "s3://my-bucket/nas")
	if err == nil {
		t.Fatal("sign-config should refuse to sign a config with validation errors")
	}
	if _, statErr := os.Stat(cfgPath + ".sig"); statErr == nil {
		t.Error("no signature should be written for an invalid config")
	}
}

// TestGhostshipConfigKeygen_CreatesOutDir guards the first command in the documented
// fleet setup. `config-keygen --out ./keys` used to fail with "no such file or
// directory" when the directory did not exist, so step one of the tutorial did not work
// on a fresh machine; `ghostship init --out` had always created its directory.
func TestGhostshipConfigKeygen_CreatesOutDir(t *testing.T) {
	// A nested path that does not exist yet — the realistic "fresh machine" shape.
	dir := filepath.Join(t.TempDir(), "fleet-keys", "nested")
	if _, err := runGhostship(t, "config-keygen", "--out", dir); err != nil {
		t.Fatalf("config-keygen should create its output directory: %v", err)
	}
	for _, name := range []string{"config-signing-private.pem", "config-signing-public.pem"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("expected %s in a freshly created dir: %v", name, err)
		}
	}
}

// TestGhostshipSignConfig_BindsWriterAndControl pins #1027: sign-config binds
// the signature to a writer and the control prefix it is pulled from, and
// validate-config says which.
func TestGhostshipSignConfig_BindsWriterAndControl(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "box.yaml")
	if err := os.WriteFile(cfgPath, []byte(floored(minimalValidBox)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGhostship(t, "config-keygen", "--out", dir); err != nil {
		t.Fatal(err)
	}
	priv := filepath.Join(dir, "config-signing-private.pem")
	pub := filepath.Join(dir, "config-signing-public.pem")

	// Without --config-url there is nothing to bind to.
	_, err := runGhostship(t, "sign-config", cfgPath, "--key", priv)
	if err == nil || !errors.Is(err, ErrUsage) || !strings.Contains(err.Error(), "--config-url") {
		t.Fatalf("sign-config without --config-url: err = %v, want a usage error naming it", err)
	}
	if _, err := runGhostship(t, "sign-config", cfgPath, "--key", priv, "--config-url", "s3://b/nas", "--writer-id", "auto"); err == nil {
		t.Error("--writer-id auto names the signing host, not the writer; it must be refused")
	}

	// The writer defaults to the config's id (box-1 has no writer_id).
	if _, err := runGhostship(t, "sign-config", cfgPath, "--key", priv, "--config-url", "s3://b/nas/"); err != nil {
		t.Fatal(err)
	}
	sigData, err := os.ReadFile(cfgPath + ".sig")
	if err != nil {
		t.Fatal(err)
	}
	sig, err := fleet.ParseConfigSignature(sigData)
	if err != nil {
		t.Fatal(err)
	}
	if sig.Format != fleet.ConfigSigFormatBound || sig.WriterID != "box-1" || sig.Control != "s3://b/nas/fleet/box-1" {
		t.Errorf("signature = %+v, want bound to box-1 at s3://b/nas/fleet/box-1", sig)
	}
	out, err := runGhostship(t, "validate-config", cfgPath, "--public-key", pub)
	if err != nil {
		t.Fatalf("validate-config: %v\n%s", err, out)
	}
	if !strings.Contains(out, `SIGNATURE: ok (bound to writer "box-1" at s3://b/nas/fleet/box-1)`) {
		t.Errorf("validate-config output:\n%s", out)
	}

	// --writer-id overrides the config.
	if _, err := runGhostship(t, "sign-config", cfgPath, "--key", priv, "--config-url", "s3://b/nas", "--writer-id", "lab-1"); err != nil {
		t.Fatal(err)
	}
	sigData, _ = os.ReadFile(cfgPath + ".sig")
	if sig, _ = fleet.ParseConfigSignature(sigData); sig.WriterID != "lab-1" || sig.Control != "s3://b/nas/fleet/lab-1" {
		t.Errorf("signature = %+v, want bound to lab-1", sig)
	}
}
