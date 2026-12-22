package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ErrUnsupportedConfigFormat is returned for a config file that isn't YAML.
// CargoShip's config is YAML only (#890).
var ErrUnsupportedConfigFormat = errors.New("unsupported config file format")

// configBaseName is the config file name, without extension, searched for in
// each of SearchDirs.
const configBaseName = ".cargoship"

// yamlExts are the accepted extensions, in search order.
var yamlExts = []string{".yaml", ".yml"}

// otherExts are formats viper would also accept by name. CargoShip doesn't
// read them, so finding one is reported rather than silently half-used.
var otherExts = []string{".json", ".toml", ".hcl", ".tfvars", ".ini", ".env", ".dotenv", ".properties", ".props", ".prop"}

// SearchDirs returns the directories searched for .cargoship.yaml, in order:
// the home directory, the user config directory's cargoship
// ($XDG_CONFIG_HOME/cargoship, or ~/.config/cargoship), then the working
// directory.
//
// #2709: XDG_CONFIG_HOME was ignored, and ~/.config/cargoship searched
// whatever it said.
func SearchDirs() []string {
	var dirs []string
	home, err := os.UserHomeDir()
	if err == nil {
		dirs = append(dirs, home)
	}
	if cfg := userConfigDir(home); cfg != "" {
		dirs = append(dirs, filepath.Join(cfg, "cargoship"))
	}
	return append(dirs, ".")
}

// userConfigDir returns XDG_CONFIG_HOME when it is an absolute path, else
// .config in home, and "" when home is "" too. The XDG Base Directory spec
// has a relative XDG_CONFIG_HOME ignored, as it is here.
func userConfigDir(home string) string {
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" && filepath.IsAbs(x) {
		return x
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".config")
}

// ResolveConfigFile decides which config file to read.
//
// With an explicit path, the file must have a YAML extension (or none, which is
// read as YAML); any other extension returns ErrUnsupportedConfigFormat. With no
// path, it returns the first .cargoship.yaml or .cargoship.yml in SearchDirs,
// or "" when there is none. If a .cargoship file in another format is found
// instead, warning names it so the caller can say it is being ignored.
//
// #2709: a file in the working directory is read only when the user
// CargoShip runs as owns it and its group and others can't write to it, as
// git's safe.directory guards a repository (untrustedConfig). A directory
// others can write to, such as a shared project tree or /tmp, could hold one
// that sets the bucket, the endpoint or the KMS key for every command run
// there. One that isn't is skipped, and warning names it and says why.
func ResolveConfigFile(explicit string) (path, warning string, err error) {
	if explicit != "" {
		ext := strings.ToLower(filepath.Ext(explicit))
		if ext != "" && !isYAMLExt(ext) {
			return "", "", fmt.Errorf("%w: %s (CargoShip reads YAML only: .yaml or .yml)", ErrUnsupportedConfigFormat, explicit)
		}
		return explicit, "", nil
	}

	dirs := SearchDirs()
	var skipped []string
	for _, dir := range dirs {
		for _, ext := range yamlExts {
			p := filepath.Join(dir, configBaseName+ext)
			info, ok := statFile(p)
			if !ok {
				continue
			}
			if dir == "." {
				if reason := untrustedConfig(p, info); reason != "" {
					skipped = append(skipped, skipWarning(p, reason))
					continue
				}
			}
			return p, strings.Join(skipped, "; "), nil
		}
	}
	if len(skipped) > 0 {
		return "", strings.Join(skipped, "; "), nil
	}
	for _, dir := range dirs {
		for _, ext := range otherExts {
			p := filepath.Join(dir, configBaseName+ext)
			if fileExists(p) {
				return "", fmt.Sprintf("ignoring %s: CargoShip reads YAML config only; convert it to %s",
					p, filepath.Join(dir, configBaseName+".yaml")), nil
			}
		}
	}
	return "", "", nil
}

// skipWarning is the warning ResolveConfigFile gives for the config file p,
// in the working directory, which it skips for reason (untrustedConfig),
// with p's absolute path.
func skipWarning(p, reason string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	return fmt.Sprintf("skipping %s: a config file in the working directory is read only when you own it and no one "+
		"else can write to it, and %s (#2709)", p, reason)
}

// WriteTarget returns the config file a command that writes the config (setup,
// config --edit) should write. It is explicit when given (YAML only, as for
// ResolveConfigFile); else the file ResolveConfigFile finds, so the change lands
// in the config in use (#982); else ~/.cargoship.yaml. Writing a new
// ~/.cargoship.yaml while another file was in use shadowed that file, since the
// home directory's .yaml is searched first.
func WriteTarget(explicit string) (string, error) {
	path, _, err := ResolveConfigFile(explicit)
	if err != nil {
		return "", err
	}
	if path != "" {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find the home directory: %w", err)
	}
	return filepath.Join(home, configBaseName+yamlExts[0]), nil
}

func isYAMLExt(ext string) bool {
	for _, e := range yamlExts {
		if ext == e {
			return true
		}
	}
	return false
}

func fileExists(p string) bool {
	_, ok := statFile(p)
	return ok
}

// statFile returns what os.Stat says of p, and whether it is a file.
func statFile(p string) (os.FileInfo, bool) {
	info, err := os.Stat(p)
	return info, err == nil && !info.IsDir()
}
