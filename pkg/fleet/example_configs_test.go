package fleet

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/scttfrdmn/cargoship/pkg/launch"
)

// repoRoot is the module root, two levels up from this package.
func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("no go.mod at %s: %v", root, err)
	}
	return root
}

// shippedGhostshipConfigs returns every ghostship config YAML the repo ships:
// a .yaml/.yml file with a top-level watch_paths key, at the repo root or
// under examples/, configs/ or docker/.
func shippedGhostshipConfigs(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	consider := func(path string) {
		ext := strings.ToLower(filepath.Ext(path))
		if ext != ".yaml" && ext != ".yml" {
			return
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var top map[string]any
		if yaml.Unmarshal(raw, &top) != nil {
			return // not a mapping document, so not a config
		}
		if _, ok := top["watch_paths"]; ok {
			files = append(files, path)
		}
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			consider(filepath.Join(root, e.Name()))
		}
	}
	for _, dir := range []string{"examples", "configs", "docker"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() {
				consider(path)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", dir, err)
		}
	}
	return files
}

// TestShippedGhostshipConfigs_HaveNoUnknownKeys keeps every example config the
// repo ships free of keys no config field reads (#1306). sign-config refuses
// such a config, and an agent ignores the key, so an example that carries one
// teaches a setting that does nothing.
func TestShippedGhostshipConfigs_HaveNoUnknownKeys(t *testing.T) {
	root := repoRoot(t)
	files := shippedGhostshipConfigs(t, root)
	if len(files) == 0 {
		t.Fatal("found no ghostship example configs; the search is broken")
	}
	for _, path := range files {
		rel, _ := filepath.Rel(root, path)
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var cfg launch.GhostShipConfig
		if err := yaml.Unmarshal(raw, &cfg); err != nil {
			t.Errorf("%s: %v", rel, err)
			continue
		}
		unknown, err := UnknownKeys(raw, &cfg)
		if err != nil {
			t.Errorf("%s: %v", rel, err)
			continue
		}
		for _, k := range unknown {
			t.Errorf("%s: %s", filepath.ToSlash(rel), k)
		}
	}
}

// TestShippedGhostshipConfigs_SetNoInertKeys keeps every example config the
// repo ships free of the keys no ghostship agent acts on: include_patterns,
// min_age and recursive on a watch path (#710), and the settings only the
// legacy daemon reads (#1462). The agent ignores them, and sign-config refuses
// a config that sets one, so an example that does teaches a setting that does
// nothing.
func TestShippedGhostshipConfigs_SetNoInertKeys(t *testing.T) {
	root := repoRoot(t)
	files := shippedGhostshipConfigs(t, root)
	if len(files) == 0 {
		t.Fatal("found no ghostship example configs; the search is broken")
	}
	for _, path := range files {
		rel, _ := filepath.Rel(root, path)
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		inert, err := InertKeys(raw)
		if err != nil {
			t.Errorf("%s: %v", rel, err)
			continue
		}
		for _, k := range inert {
			t.Errorf("%s: %s", filepath.ToSlash(rel), k)
		}
	}
}
