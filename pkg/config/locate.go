package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/viper"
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
// the home directory, $XDG_CONFIG_HOME/cargoship when XDG_CONFIG_HOME is an
// absolute path other than ~/.config, ~/.config/cargoship, then the working
// directory.
//
// #2709: XDG_CONFIG_HOME was ignored, and ~/.config/cargoship searched
// whatever it said. #2709 review: ~/.config/cargoship is still searched,
// after $XDG_CONFIG_HOME/cargoship. Searching only the one XDG_CONFIG_HOME
// names stopped a config in ~/.config/cargoship from applying, with
// security.require_encryption in it, without a word. When both hold one,
// the search reads $XDG_CONFIG_HOME's and warns of the other.
func SearchDirs() []string {
	dirs, _, _ := searchDirs()
	return dirs
}

// searchDirs is SearchDirs, with $XDG_CONFIG_HOME/cargoship and
// ~/.config/cargoship, each "" when it isn't searched.
func searchDirs() (dirs []string, xdg, dotConfig string) {
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}
	if home != "" {
		dirs = append(dirs, home)
		dotConfig = filepath.Join(home, ".config", "cargoship")
	}
	// The XDG Base Directory spec has a relative XDG_CONFIG_HOME ignored, as
	// it is here.
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" && filepath.IsAbs(x) {
		if xdg = filepath.Join(x, "cargoship"); xdg == dotConfig {
			xdg = ""
		}
	}
	for _, d := range []string{xdg, dotConfig} {
		if d != "" {
			dirs = append(dirs, d)
		}
	}
	return append(dirs, "."), xdg, dotConfig
}

// shadowWarning is the warning the search gives when it reads the config
// file in xdg, $XDG_CONFIG_HOME/cargoship, and dotConfig,
// ~/.config/cargoship, holds one too, which it doesn't read: "" when it
// holds none.
func shadowWarning(read, xdg, dotConfig string) string {
	for _, ext := range yamlExts {
		if p := filepath.Join(dotConfig, configBaseName+ext); fileExists(p) {
			return fmt.Sprintf("ignoring %s: %s is read in its place, as XDG_CONFIG_HOME is %s; move the settings "+
				"you want into it, and remove the other (#2709)", p, read, filepath.Dir(xdg))
		}
	}
	return ""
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
// there. One that isn't is skipped, and warning names it and says why. A
// reader of the file reads it with LoadConfigFile, which reads the bytes
// from the handle it checked, not the path again.
func ResolveConfigFile(explicit string) (path, warning string, err error) {
	cf, warning, err := findConfigFile(explicit, openCwdConfig, false)
	if cf != nil {
		path = cf.Path
	}
	return path, warning, err
}

// ConfigFile is a config file as LoadConfigFile found and read it.
type ConfigFile struct {
	// Path is where it was found.
	Path string
	// Data is its bytes, read from the handle the search checked, when Err
	// is nil.
	Data []byte
	// Err is why it couldn't be read.
	Err error

	// absent is whether no file was at Path when the search looked
	// (WriteNewConfigKeys).
	absent bool
}

// LoadConfigFile is ResolveConfigFile, with the file it finds read: nil when
// there is none. The search opens each candidate once, checks the open
// handle's owner and mode (untrustedConfig), and reads the bytes from that
// handle, so a file put at the path after the check is never read (#2709).
// Read through ParseFileSettings or ReadInto, nothing reads the path again.
func LoadConfigFile(explicit string) (*ConfigFile, string, error) {
	return findConfigFile(explicit, openCwdConfig, true)
}

// openCwdConfig opens p, a config file the search looks for in the working
// directory, with cwdOpenFlags.
func openCwdConfig(p string) (*os.File, error) {
	return os.OpenFile(p, cwdOpenFlags, 0)
}

// Settings returns the settings of cf (ParseFileSettings), or why it
// couldn't be read.
func (cf *ConfigFile) Settings() (*FileSettings, error) {
	if cf.Err != nil {
		return &FileSettings{Path: cf.Path}, fmt.Errorf("read %s: %w", cf.Path, cf.Err)
	}
	return ParseFileSettings(cf.Path, cf.Data)
}

// ReadInto reads cf into v, as YAML, the format each name the search takes
// has (yamlExts, or none), from its bytes: v never opens the path.
func (cf *ConfigFile) ReadInto(v *viper.Viper) error {
	if cf.Err != nil {
		return cf.Err
	}
	v.SetConfigType("yaml")
	return v.ReadConfig(bytes.NewReader(cf.Data))
}

// findConfigFile is ResolveConfigFile, with each candidate in the working
// directory opened with open, and, with read, the one it finds read
// (LoadConfigFile). The others are opened with os.Open, and only to be read.
func findConfigFile(explicit string, open func(string) (*os.File, error), read bool) (*ConfigFile, string, error) {
	if explicit != "" {
		ext := strings.ToLower(filepath.Ext(explicit))
		if ext != "" && !isYAMLExt(ext) {
			return nil, "", fmt.Errorf("%w: %s (CargoShip reads YAML only: .yaml or .yml)", ErrUnsupportedConfigFormat, explicit)
		}
		// A path the user names is opened as named, without cwdOpenFlags: a
		// FIFO, such as a shell's <(...), is read as its writer writes it.
		cf := &ConfigFile{Path: explicit}
		if read {
			cf.Data, cf.Err = readConfig(explicit, os.Open)
		}
		return cf, "", nil
	}

	dirs, xdg, dotConfig := searchDirs()
	var skipped []string
	for _, dir := range dirs {
		for _, ext := range yamlExts {
			p := filepath.Join(dir, configBaseName+ext)
			opener, cwd := os.Open, dir == "."
			if cwd {
				opener = open
			}
			cf, reason, found := openCandidate(p, opener, cwd, read)
			if !found {
				continue
			}
			if reason != "" {
				skipped = append(skipped, skipWarning(p, reason))
				continue
			}
			if dir == xdg {
				if w := shadowWarning(p, xdg, dotConfig); w != "" {
					skipped = append(skipped, w)
				}
			}
			return cf, strings.Join(skipped, "; "), nil
		}
	}
	if len(skipped) > 0 {
		return nil, strings.Join(skipped, "; "), nil
	}
	for _, dir := range dirs {
		for _, ext := range otherExts {
			p := filepath.Join(dir, configBaseName+ext)
			if fileExists(p) {
				return nil, fmt.Sprintf("ignoring %s: CargoShip reads YAML config only; convert it to %s",
					p, filepath.Join(dir, configBaseName+".yaml")), nil
			}
		}
	}
	return nil, "", nil
}

// openCandidate opens p, a config file the search looks for, with open, and
// reports whether a file is there (found). With check, reason is why it
// must not be read (untrustedConfig), judged by the open handle; with read,
// cf.Data is its bytes, read from that handle.
//
// A file that is there but can't be opened, as os.Stat finds it, is the one
// in use, and cf.Err says why it can't be read, as before #2709, when the
// search stat'ed each candidate. In the working directory, where its owner
// can't be checked then, it is skipped.
//
// With neither check nor read, p is only stat'ed, as before #2709: an open
// of a FIFO a daemon feeds would wait for it to write, and take what it
// wrote from the read that follows (#2709 review).
func openCandidate(p string, open func(string) (*os.File, error), check, read bool) (cf *ConfigFile, reason string,
	found bool) {
	if !check && !read {
		if !fileExists(p) {
			return nil, "", false
		}
		return &ConfigFile{Path: p}, "", true
	}
	f, err := open(p)
	if err != nil {
		if !fileExists(p) {
			return nil, "", false
		}
		if check {
			return nil, fmt.Sprintf("CargoShip can't open it to check its owner (%v)", err), true
		}
		return &ConfigFile{Path: p, Err: err}, "", true
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	switch {
	case err == nil && info.IsDir():
		return nil, "", false
	case err != nil && check:
		return nil, fmt.Sprintf("CargoShip can't check its owner (%v)", err), true
	case err != nil:
		return &ConfigFile{Path: p, Err: err}, "", true
	case check && !info.Mode().IsRegular():
		return nil, "it isn't a regular file", true
	case check:
		if reason := untrustedConfig(f, info); reason != "" {
			return nil, reason, true
		}
	}
	cf = &ConfigFile{Path: p}
	if read {
		cf.Data, cf.Err = io.ReadAll(f)
	}
	return cf, "", true
}

// readConfig reads the config file at p, opened with open.
func readConfig(p string, open func(string) (*os.File, error)) ([]byte, error) {
	f, err := open(p)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(f)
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
	return homeConfig()
}

// LoadWriteTarget is WriteTarget, with the file it returns read as
// LoadConfigFile reads it, from the handle the search checked (#2709): cf is
// nil when there is no file there yet. cf.WriteKeys writes it only while it
// holds what cf read.
func LoadWriteTarget(explicit string) (path string, cf *ConfigFile, err error) {
	cf, _, err = LoadConfigFile(explicit)
	if err != nil {
		return "", nil, err
	}
	if cf != nil {
		if explicit != "" && errors.Is(cf.Err, fs.ErrNotExist) {
			return explicit, nil, nil
		}
		return cf.Path, cf, nil
	}
	path, err = homeConfig()
	return path, nil, err
}

// homeConfig is ~/.cargoship.yaml, the config file a command that writes the
// config writes when none is in use.
func homeConfig() (string, error) {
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
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}
