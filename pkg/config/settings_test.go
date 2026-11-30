package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func writeSettingsFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), ".cargoship.yaml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// readSettingsFromText is ReadFileSettings for YAML held in a string.
func readSettingsFromText(t *testing.T, text string) (*FileSettings, error) {
	t.Helper()
	return ReadFileSettings(writeSettingsFile(t, text))
}

// TestReadFileSettings pins #989: the keys CargoShip reads are extracted
// without defaults filled in, and every other key the file sets is reported.
func TestReadFileSettings(t *testing.T) {
	p := writeSettingsFile(t, `# a user's config
aws:
  region: eu-north-1
  profile: research
  max_retries: 5
storage:
  default_bucket: lab
  default_storage_class: glacier
  kms_key_id: alias/lab
  sse_encryption: false
  object_tagging:
    Project: genome
security:
  require_encryption: true
  allowed_regions: [eu-north-1]
magika:
  enabled: true
  batch_size: 50
cost_control:
  budgets:
    - project: genome
      cost_usd: 1000
upload: {}
`)
	s, err := ReadFileSettings(p)
	if err != nil {
		t.Fatal(err)
	}
	want := FileSettings{
		Path: p, Region: "eu-north-1", Profile: "research", KMSKeyID: "alias/lab", StorageClass: "GLACIER",
		RequireEncryption: true, SSEDisabled: true,
		Unread: []string{"aws.max_retries", "security.allowed_regions", "storage.default_bucket",
			"storage.object_tagging.Project", "upload"},
		CostControl: []string{"cost_control.budgets"},
	}
	if !reflect.DeepEqual(*s, want) {
		t.Fatalf("got  %+v\nwant %+v", *s, want)
	}
}

func TestReadFileSettings_UnsetIsEmpty(t *testing.T) {
	s, err := ReadFileSettings(writeSettingsFile(t, "storage:\n  sse_encryption: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if s.Region != "" || s.Profile != "" || s.KMSKeyID != "" || s.StorageClass != "" || s.RequireEncryption || s.SSEDisabled {
		t.Fatalf("an unset key must read as unset, got %+v", s)
	}
	if len(s.Unread) != 0 || len(s.CostControl) != 0 {
		t.Fatalf("every key here is read: %+v", s)
	}
}

func TestReadFileSettings_EmptyAndBroken(t *testing.T) {
	if s, err := ReadFileSettings(writeSettingsFile(t, "")); err != nil || s.Region != "" {
		t.Fatalf("empty file: %+v, %v", s, err)
	}
	if _, err := ReadFileSettings(writeSettingsFile(t, "aws: [broken")); err == nil {
		t.Fatal("unparseable YAML must be an error")
	}
	if _, err := ReadFileSettings(writeSettingsFile(t, "- a\n- b\n")); err == nil {
		t.Fatal("a YAML list is not a config")
	}
	if _, err := ReadFileSettings(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Fatal("a missing file must be an error")
	}
}

func TestLoadFileSettings_UsesTheResolvedFile(t *testing.T) {
	home, _ := isolate(t)
	s, err := LoadFileSettings("")
	if err != nil || s.Path != "" {
		t.Fatalf("no config: %+v, %v", s, err)
	}
	p := filepath.Join(home, ".cargoship.yml")
	if err := os.WriteFile(p, []byte("aws:\n  region: sa-east-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err = LoadFileSettings("")
	if err != nil || s.Path != p || s.Region != "sa-east-1" {
		t.Fatalf("got %+v, %v; want the region from %s", s, err, p)
	}
}
