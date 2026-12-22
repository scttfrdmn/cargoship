package cmd

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestGhostshipInit_ComposeHardensTheAgent pins #2630 area E: the compose
// file `ghostship init` emits ran the agent with a writable root filesystem,
// Docker's default capabilities and no no-new-privileges, though it writes
// only to its state volume and /tmp and runs as a non-root user. It now sets
// read_only, a tmpfs /tmp, cap_drop ALL and no-new-privileges, and the state
// volume is still mounted, so the agent's resume state and manifest cache
// stay writable.
func TestGhostshipInit_ComposeHardensTheAgent(t *testing.T) {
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
	defer func() {
		if t.Failed() {
			t.Logf("compose.yaml:\n%s", raw)
		}
	}()
	var compose struct {
		Services map[string]struct {
			ReadOnly    bool     `yaml:"read_only"`
			Tmpfs       []string `yaml:"tmpfs"`
			CapDrop     []string `yaml:"cap_drop"`
			SecurityOpt []string `yaml:"security_opt"`
			Volumes     []string `yaml:"volumes"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(raw, &compose); err != nil {
		t.Fatalf("compose.yaml is not valid YAML: %v", err)
	}
	svc, ok := compose.Services["ghostship"]
	if !ok {
		t.Fatal("compose.yaml has no ghostship service")
	}
	if !svc.ReadOnly {
		t.Error("read_only isn't true: the agent's root filesystem is writable")
	}
	if !slices.Contains(svc.Tmpfs, "/tmp") {
		t.Errorf("tmpfs is %q, want /tmp, which a read-only root filesystem leaves unwritable", svc.Tmpfs)
	}
	if !slices.Contains(svc.CapDrop, "ALL") {
		t.Errorf("cap_drop is %q, want ALL", svc.CapDrop)
	}
	if !slices.Contains(svc.SecurityOpt, "no-new-privileges:true") {
		t.Errorf("security_opt is %q, want no-new-privileges:true", svc.SecurityOpt)
	}
	if !slices.Contains(svc.Volumes, "cargoship-state:/home/cargoship/.cargoship") {
		t.Errorf("volumes are %q: the state volume, which must stay writable, isn't mounted", svc.Volumes)
	}
}
