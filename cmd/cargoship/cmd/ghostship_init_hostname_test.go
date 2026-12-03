package cmd

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestGhostshipInit_ComposeSetsHostname pins #703: the compose file `ghostship
// init` emits set no hostname:, so the agent's heartbeat recorded the
// container id (7328eee1f289) and `fleet status` couldn't say which box had
// gone dark. It now sets one from the writer id, as a string, even for an id
// YAML would read as a number, and the --writer-id argument is a string too.
func TestGhostshipInit_ComposeSetsHostname(t *testing.T) {
	keyDir := t.TempDir()
	if out, err := runGhostship(t, "config-keygen", "--out", keyDir); err != nil {
		t.Fatalf("config-keygen: %v\n%s", err, out)
	}
	pub := filepath.Join(keyDir, "config-signing-public.pem")

	tests := []struct{ id, host string }{
		{"lab-nas-1", "lab-nas-1"},
		{"1e3", "1e3"}, // a float to YAML
		{"007", "007"}, // an integer to YAML
		{"lab_nas_1", "lab-nas-1"},
		{"-lab.nas-", "lab.nas"},
	}
	for _, tt := range tests {
		t.Run(tt.id, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "bundle")
			if o, err := runGhostship(t, "init", "s3://backups/nas", "--writer-id", tt.id,
				"--public-key", pub, "--out", out); err != nil {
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
				Services map[string]map[string]yaml.Node `yaml:"services"`
			}
			if err := yaml.Unmarshal(raw, &compose); err != nil {
				t.Fatalf("compose.yaml is not valid YAML: %v", err)
			}
			svc, ok := compose.Services["ghostship"]
			if !ok {
				t.Fatal("compose.yaml has no ghostship service")
			}
			switch host, ok := svc["hostname"]; {
			case !ok:
				t.Error("the ghostship service sets no hostname:, so fleet status shows the container id")
			case host.Kind != yaml.ScalarNode || host.ShortTag() != "!!str" || host.Value != tt.host:
				t.Errorf("hostname: is %s %q, want the string %q", host.ShortTag(), host.Value, tt.host)
			}

			// The agent's --writer-id must reach it as written too: an
			// unquoted 007 is the integer 7 to YAML, a writer whose config
			// lives somewhere else.
			cmdNode := svc["command"]
			var arg *yaml.Node
			for i := 0; i+1 < len(cmdNode.Content); i++ {
				if cmdNode.Content[i].Value == "--writer-id" {
					arg = cmdNode.Content[i+1]
				}
			}
			if arg == nil {
				t.Fatal("the ghostship command passes no --writer-id")
			}
			if arg.ShortTag() != "!!str" || arg.Value != tt.id {
				t.Errorf("--writer-id is %s %q, want the string %q", arg.ShortTag(), arg.Value, tt.id)
			}
		})
	}
}

// dockerHostname is the host name form the Docker daemon accepts (RFC 1123:
// dot-separated labels of letters, digits and inner hyphens).
var dockerHostname = regexp.MustCompile(`^(([[:alnum:]]|[[:alnum:]][[:alnum:]\-]*[[:alnum:]])\.)*([[:alnum:]]|[[:alnum:]][[:alnum:]\-]*[[:alnum:]])$`)

// TestComposeHostname: every writer id gives a host name Docker accepts, or
// none, in which case the compose file asks for one instead of setting an
// invalid one, which would fail `docker compose up`.
func TestComposeHostname(t *testing.T) {
	tests := []struct{ id, want string }{
		{"lab-nas-1", "lab-nas-1"},
		{"Lab.NAS.1", "Lab.NAS.1"},
		{"lab_nas_1", "lab-nas-1"},
		{"_lab_", "lab"},
		{".hidden", "hidden"},
		{"a.-b-.c", "a.b.c"},
		{"_", ""},
		{"-.-", ""},
	}
	for _, tt := range tests {
		got := composeHostname(tt.id)
		if got != tt.want {
			t.Errorf("composeHostname(%q) = %q, want %q", tt.id, got, tt.want)
		}
		line := composeHostnameLine(tt.id)
		if got == "" {
			if !strings.HasPrefix(strings.TrimSpace(line), "#") {
				t.Errorf("composeHostnameLine(%q) = %q, want a comment asking for a host name", tt.id, line)
			}
			continue
		}
		if !dockerHostname.MatchString(got) {
			t.Errorf("composeHostname(%q) = %q, which Docker refuses", tt.id, got)
		}
		if want := "    hostname: \"" + got + "\"\n"; line != want {
			t.Errorf("composeHostnameLine(%q) = %q, want %q", tt.id, line, want)
		}
	}
}
