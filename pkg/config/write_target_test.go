package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestWriteTarget pins #982: a command that writes the config writes the file
// in use, not always ~/.cargoship.yaml.
func TestWriteTarget(t *testing.T) {
	t.Run("explicit wins", func(t *testing.T) {
		home, _ := isolate(t)
		touch(t, filepath.Join(home, ".cargoship.yml"))
		want := filepath.Join(t.TempDir(), "cargoship.yaml")
		got, err := WriteTarget(want)
		if err != nil || got != want {
			t.Fatalf("got %q, %v; want %q", got, err, want)
		}
	})
	t.Run("explicit non-YAML is refused", func(t *testing.T) {
		isolate(t)
		if _, err := WriteTarget(filepath.Join(t.TempDir(), "cargoship.toml")); !errors.Is(err, ErrUnsupportedConfigFormat) {
			t.Fatalf("err = %v, want ErrUnsupportedConfigFormat", err)
		}
	})
	for _, rel := range []string{".cargoship.yml", filepath.Join(".config", "cargoship", ".cargoship.yaml")} {
		t.Run("the active "+rel, func(t *testing.T) {
			home, _ := isolate(t)
			want := filepath.Join(home, rel)
			touch(t, want)
			got, err := WriteTarget("")
			if err != nil || got != want {
				t.Fatalf("got %q, %v; want %q", got, err, want)
			}
		})
	}
	t.Run("none: ~/.cargoship.yaml", func(t *testing.T) {
		home, _ := isolate(t)
		got, err := WriteTarget("")
		if want := filepath.Join(home, ".cargoship.yaml"); err != nil || got != want {
			t.Fatalf("got %q, %v; want %q", got, err, want)
		}
	})
}

// TestWriteConfigSections_ThroughSymlinks pins #982: the file a symlink points
// to is updated and the link is kept, through a chain of links and a dangling
// one.
func TestWriteConfigSections_ThroughSymlinks(t *testing.T) {
	cfg := DefaultConfig()
	cfg.AWS.Region = "eu-north-1"
	link := func(t *testing.T, target, at string) {
		t.Helper()
		if err := os.Symlink(target, at); err != nil {
			t.Skipf("symlinks unavailable here: %v", err)
		}
	}
	check := func(t *testing.T, linkPath, realPath string) {
		t.Helper()
		if _, err := WriteConfigSections(linkPath, cfg, []string{"aws"}); err != nil {
			t.Fatalf("WriteConfigSections: %v", err)
		}
		fi, err := os.Lstat(linkPath)
		if err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("%s is no longer a symlink (%v)", linkPath, err)
		}
		data, err := os.ReadFile(realPath)
		if err != nil || !strings.Contains(string(data), "eu-north-1") {
			t.Fatalf("target %s not updated: %q, %v", realPath, data, err)
		}
	}

	t.Run("chain of links", func(t *testing.T) {
		dir := t.TempDir()
		real := filepath.Join(dir, "real.yaml")
		if err := os.WriteFile(real, []byte(floored("# keep me\naws:\n  region: us-west-2\n")), 0o600); err != nil {
			t.Fatal(err)
		}
		link(t, real, filepath.Join(dir, "mid.yaml"))
		top := filepath.Join(dir, ".cargoship.yaml")
		link(t, "mid.yaml", top) // relative
		check(t, top, real)
		if _, err := os.Stat(real + ".bak"); err != nil {
			t.Fatalf("the backup belongs beside the real file: %v", err)
		}
	})
	t.Run("dangling link", func(t *testing.T) {
		dir := t.TempDir()
		real := filepath.Join(dir, "dotfiles", "cargoship.yaml")
		if err := os.MkdirAll(filepath.Dir(real), 0o700); err != nil {
			t.Fatal(err)
		}
		top := filepath.Join(dir, ".cargoship.yaml")
		link(t, filepath.Join("dotfiles", "cargoship.yaml"), top)
		check(t, top, real)
	})
	t.Run("link loop is an error, not a hang", func(t *testing.T) {
		dir := t.TempDir()
		a, b := filepath.Join(dir, "a.yaml"), filepath.Join(dir, "b.yaml")
		link(t, b, a)
		link(t, a, b)
		if _, err := WriteConfigSections(a, cfg, []string{"aws"}); err == nil || !strings.Contains(err.Error(), "symbolic links") {
			t.Fatalf("err = %v, want a too-many-links error", err)
		}
	})
}
