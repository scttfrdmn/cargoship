package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// writeSettingsFile writes content as a config file for this release
// (floored, #3166) and returns its path.
func writeSettingsFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), ".cargoship.yaml")
	if err := os.WriteFile(p, []byte(floored(content)), 0o600); err != nil {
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
  max_budget: 1000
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
		CostControl: []string{"cost_control.max_budget"}, // #3048: an unknown key is refused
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
	if err := os.WriteFile(p, []byte(floored("aws:\n  region: sa-east-1\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err = LoadFileSettings("")
	if err != nil || s.Path != p || s.Region != "sa-east-1" {
		t.Fatalf("got %+v, %v; want the region from %s", s, err, p)
	}
}

// TestReadFileSettings_CommentsAndBareSections: a file of only comments (the
// example), or with a bare section that would hold read keys, sets nothing and
// warns about nothing.
func TestReadFileSettings_CommentsAndBareSections(t *testing.T) {
	for _, text := range []string{"# only\n# comments\n", "aws:\nstorage: {}\n# region: x\n"} {
		s, err := readSettingsFromText(t, text)
		if err != nil {
			t.Fatalf("%q: %v", text, err)
		}
		if s.Region != "" || len(s.Unread) != 0 {
			t.Fatalf("%q: %+v", text, s)
		}
	}
}

// TestWriteConfigKeys pins the writer setup uses (#989): only the given keys
// are set, every other key and comment survives, a comment-only file keeps its
// comments, and a new file starts with the header.
func TestWriteConfigKeys(t *testing.T) {
	t.Run("existing file", func(t *testing.T) {
		p := writeSettingsFile(t, "# mine\naws:\n  region: us-west-2 # keep this comment\n  max_retries: 5\nupload:\n  chunk_size: 8MB\n")
		backup, err := WriteConfigKeys(p, map[string]string{"aws.profile": "research", "storage.kms_key_id": "alias/k"}, "HEADER")
		if err != nil || backup != p+".bak" {
			t.Fatalf("WriteConfigKeys: %q, %v", backup, err)
		}
		data, _ := os.ReadFile(p)
		for _, want := range []string{"# mine", "keep this comment", "max_retries: 5", "chunk_size: 8MB", "profile: research", "kms_key_id: alias/k"} {
			if !strings.Contains(string(data), want) {
				t.Errorf("missing %q in:\n%s", want, data)
			}
		}
		if strings.Contains(string(data), "HEADER") {
			t.Errorf("the header is for new files only:\n%s", data)
		}
	})
	t.Run("new file", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "new.yaml")
		backup, err := WriteConfigKeys(p, map[string]string{"aws.region": "eu-west-1"}, "written by setup")
		if err != nil || backup != "" {
			t.Fatalf("WriteConfigKeys: %q, %v", backup, err)
		}
		s, err := ReadFileSettings(p)
		if err != nil || s.Region != "eu-west-1" || len(s.Unread) != 0 {
			t.Fatalf("got %+v, %v", s, err)
		}
		data, _ := os.ReadFile(p)
		if !strings.HasPrefix(string(data), "# written by setup") {
			t.Errorf("want the header first:\n%s", data)
		}
	})
	t.Run("new file, nothing chosen", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "new.yaml")
		if _, err := WriteConfigKeys(p, nil, "written by setup"); err != nil {
			t.Fatal(err)
		}
		if s, err := ReadFileSettings(p); err != nil || len(s.Unread) != 0 || s.Region != "" {
			t.Fatalf("got %+v, %v", s, err)
		}
	})
	t.Run("comment-only file", func(t *testing.T) {
		p := writeSettingsFile(t, GenerateExampleConfig())
		if _, err := WriteConfigKeys(p, map[string]string{"aws.region": "ap-south-1"}, ""); err != nil {
			t.Fatal(err)
		}
		data, _ := os.ReadFile(p)
		if !strings.Contains(string(data), "Uncomment and set") {
			t.Errorf("the example's comments must survive:\n%s", data)
		}
		if s, err := ReadFileSettings(p); err != nil || s.Region != "ap-south-1" {
			t.Fatalf("got %+v, %v", s, err)
		}
	})
}
