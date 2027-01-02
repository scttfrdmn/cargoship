package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestCheckConfigFile pins #1349: a config file that exists but can't be read
// or parsed is an error naming the file; no file, an empty one, or one with
// only comments is not.
func TestCheckConfigFile(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		bad        bool
	}{
		{"valid", "aws:\n  region: eu-west-1\n", false},
		{"empty", "", false},
		{"comments only", "# nothing set\n", false},
		{"syntax error", "security:\n  require_encryption: true\nstorage: [x\n", true},
		{"not a mapping", "- a\n- b\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := writeSettingsFile(t, tc.text)
			err := CheckConfigFile(p)
			if !tc.bad {
				if err != nil {
					t.Fatalf("CheckConfigFile = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, ErrUnreadableConfig) || !strings.Contains(err.Error(), p) {
				t.Fatalf("CheckConfigFile = %v, want ErrUnreadableConfig naming %s", err, p)
			}
		})
	}

	t.Run("no file", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		t.Chdir(t.TempDir())
		if err := CheckConfigFile(""); err != nil {
			t.Fatalf("with no config file, CheckConfigFile = %v, want nil", err)
		}
	})

	t.Run("unreadable", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("needs Unix permissions and a non-root user")
		}
		p := filepath.Join(t.TempDir(), ".cargoship.yaml")
		if err := os.WriteFile(p, []byte(floored("aws:\n  region: eu-west-1\n")), 0o000); err != nil {
			t.Fatal(err)
		}
		if err := CheckConfigFile(p); !errors.Is(err, ErrUnreadableConfig) {
			t.Fatalf("CheckConfigFile = %v, want ErrUnreadableConfig", err)
		}
	})
}
