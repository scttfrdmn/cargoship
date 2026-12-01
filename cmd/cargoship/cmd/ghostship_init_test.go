package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/launch"
	"gopkg.in/yaml.v3"
)

func TestGhostshipInit_GeneratesBundle(t *testing.T) {
	keyDir := t.TempDir()
	if _, err := runGhostship(t, "config-keygen", "--out", keyDir); err != nil {
		t.Fatal(err)
	}
	pub := filepath.Join(keyDir, "config-signing-public.pem")
	out := filepath.Join(t.TempDir(), "bundle")

	if _, err := runGhostship(t, "init", "s3://backups/nas",
		"--writer-id", "lab-nas-1", "--kms-key-arn", "arn:aws:kms:us-west-2:111122223333:key/abcd",
		"--public-key", pub, "--out", out); err != nil {
		t.Fatalf("init: %v", err)
	}

	for _, name := range []string{"iam-policy.json", "config.yaml", "config-signing-public.pem", "compose.yaml", "README.md"} {
		if _, err := os.Stat(filepath.Join(out, name)); err != nil {
			t.Fatalf("expected bundle file %s: %v", name, err)
		}
	}

	// The emitted policy is write-only: WriterObjectAccess is PutObject plus the
	// PutObjectTagging opt-in chunk tags need (#1077), there is no DeleteObject
	// anywhere, and kms:Decrypt is granted only through S3, for SSE-KMS multipart
	// uploads (#990).
	policyBytes, _ := os.ReadFile(filepath.Join(out, "iam-policy.json"))
	s := string(policyBytes)
	for _, forbidden := range []string{"s3:DeleteObject", "s3:*", "kms:*"} {
		if strings.Contains(s, forbidden) {
			t.Errorf("write-only bundle policy must not contain %q:\n%s", forbidden, s)
		}
	}
	var doc struct {
		Statement []struct {
			Sid       string
			Action    []string
			Condition map[string]map[string][]string
		}
	}
	if err := json.Unmarshal(policyBytes, &doc); err != nil {
		t.Fatalf("iam-policy.json is not valid JSON: %v", err)
	}
	var decryptViaS3 bool
	for _, st := range doc.Statement {
		if st.Sid == "WriterObjectAccess" {
			if want := []string{"s3:PutObject", "s3:PutObjectTagging"}; strings.Join(st.Action, ",") != strings.Join(want, ",") {
				t.Errorf("write-only object actions = %v, want %v", st.Action, want)
			}
		}
		for _, a := range st.Action {
			if a != "kms:Decrypt" {
				continue
			}
			if len(st.Condition["StringLike"]["kms:ViaService"]) == 0 {
				t.Errorf("%s grants kms:Decrypt without a kms:ViaService condition", st.Sid)
			}
			decryptViaS3 = true
		}
	}
	if !decryptViaS3 {
		t.Error("a KMS bundle policy needs kms:Decrypt through S3, or SSE-KMS multipart uploads are denied (#990)")
	}

	// The baked public key matches the input.
	baked, _ := os.ReadFile(filepath.Join(out, "config-signing-public.pem"))
	orig, _ := os.ReadFile(pub)
	if string(baked) != string(orig) {
		t.Error("baked public key does not match the input key")
	}

	// The config skeleton is structurally valid (parses; passes ValidateConfig).
	cfgBytes, _ := os.ReadFile(filepath.Join(out, "config.yaml"))
	var cfg launch.GhostShipConfig
	if err := yaml.Unmarshal(cfgBytes, &cfg); err != nil {
		t.Fatalf("config.yaml does not parse: %v", err)
	}
	for _, is := range launch.ValidateConfig(&cfg) {
		if is.Severity == launch.SeverityError {
			t.Errorf("config skeleton has a validation error: %s: %s", is.Field, is.Message)
		}
	}
	if cfg.WriterID != "lab-nas-1" || cfg.Version != 1 {
		t.Errorf("config skeleton = %+v, want writer_id lab-nas-1 version 1", cfg)
	}
	// #990: --kms-key-arn used to shape the policy only, so the agent stored its
	// data under the bucket's default encryption.
	if cfg.S3Config.KMSKeyID != "arn:aws:kms:us-west-2:111122223333:key/abcd" {
		t.Errorf("config skeleton s3_config.kms_key_id = %q, want the --kms-key-arn", cfg.S3Config.KMSKeyID)
	}

	// Compose wires the writer + config-url and mounts credentials as a file (no env).
	compose := mustRead(t, filepath.Join(out, "compose.yaml"))
	for _, want := range []string{"lab-nas-1", "--config-url", "s3://backups/nas"} {
		if !strings.Contains(compose, want) {
			t.Errorf("compose.yaml missing %q", want)
		}
	}
	if strings.Contains(compose, "AWS_SECRET_ACCESS_KEY") || strings.Contains(compose, "environment:") {
		t.Errorf("compose.yaml must not pass credentials via environment:\n%s", compose)
	}

	// Credential + state paths must match the HOME of the non-root user the published
	// image runs as (uid 65532, /home/cargoship). The AWS SDK reads
	// $HOME/.aws/credentials, so a /root/... mount means the agent starts with no
	// credentials and cannot write its state — it would fail only at deploy time on the
	// NAS, which is the worst place to discover it.
	for _, want := range []string{
		"/home/cargoship/.aws/credentials",
		"/home/cargoship/.cargoship",
	} {
		if !strings.Contains(compose, want) {
			t.Errorf("compose.yaml should mount %q (must match the image's non-root HOME)", want)
		}
	}
	if strings.Contains(compose, "/root/") {
		t.Errorf("compose.yaml must not mount under /root — the image runs as non-root:\n%s", compose)
	}

	// The image reference must be a PUBLISHED one; the old "cargoship:latest" default
	// existed nowhere, so `docker compose up -d` failed on the pull.
	if !strings.Contains(compose, "ghcr.io/scttfrdmn/cargoship:") {
		t.Errorf("compose.yaml should reference the published GHCR image, got:\n%s", compose)
	}
	if strings.Contains(compose, "image: cargoship:latest") {
		t.Error("compose.yaml references the unpublished cargoship:latest image")
	}
}

func TestGhostshipInit_RequiresPublicKey(t *testing.T) {
	_, err := runGhostship(t, "init", "s3://b/p", "--writer-id", "w1", "--out", t.TempDir())
	if err == nil {
		t.Fatal("init should require --public-key")
	}
}

func TestGhostshipInit_NoClobber(t *testing.T) {
	keyDir := t.TempDir()
	if _, err := runGhostship(t, "config-keygen", "--out", keyDir); err != nil {
		t.Fatal(err)
	}
	pub := filepath.Join(keyDir, "config-signing-public.pem")
	out := filepath.Join(t.TempDir(), "bundle")
	if _, err := runGhostship(t, "init", "s3://b/nas", "--writer-id", "w1", "--public-key", pub, "--out", out); err != nil {
		t.Fatalf("first init: %v", err)
	}
	if _, err := runGhostship(t, "init", "s3://b/nas", "--writer-id", "w1", "--public-key", pub, "--out", out); err == nil {
		t.Fatal("second init into the same dir should refuse to overwrite")
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}
