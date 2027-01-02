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
	"sync"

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
//
// #2709 review: XDG_CONFIG_HOME and ~/.config are compared as directories
// (samePath), not as strings, so a home reached through a symbolic link,
// /home/u with /home a link to /usr/home, and XDG_CONFIG_HOME naming the
// real path, isn't searched twice.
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
		if xdg = filepath.Join(x, "cargoship"); home != "" && samePath(x, filepath.Join(home, ".config")) {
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
// holds none, or only the file read, by a link (#2709 review), which the
// warning told the user to remove. p is the file it doesn't read.
func shadowWarning(read, xdg, dotConfig string) (p, warning string) {
	for _, ext := range yamlExts {
		if p := filepath.Join(dotConfig, configBaseName+ext); fileExists(p) && !samePath(p, read) {
			return p, fmt.Sprintf("ignoring %s: %s is read in its place, as XDG_CONFIG_HOME is %s; move the settings "+
				"you want into it, and remove the other (#2709)", p, read, filepath.Dir(xdg))
		}
	}
	return "", ""
}

// samePath is whether a and b name the same file or directory: as
// os.SameFile has it when both are there, so a symbolic link in either is
// seen through, else when they are the same path (#2709 review).
func samePath(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	// #nosec G703 -- a and b are the config search's own directories and files, from the user's
	// XDG_CONFIG_HOME and home directory, which the search reads anyway; a stat reads nothing.
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}
	bi, err := os.Stat(b)
	return err == nil && os.SameFile(ai, bi)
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
//
// #2709 review: a symbolic link there is followed only when the user owns
// the link, and a file with more than one hard link is skipped. Either may
// be another of the user's files, linked there by someone else, which
// passed the check of the file opened.
func ResolveConfigFile(explicit string) (path, warning string, err error) {
	cf, warning, err := findConfigFile(explicit, theCwdSearch(), false)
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
	// cwd is whether the search found it in the working directory, where a
	// command that writes the config doesn't write a link (refuseCwdLink).
	cwd bool
}

// LoadConfigFile is ResolveConfigFile, with the file it finds read: nil when
// there is none. The search opens each candidate once, checks the open
// handle's owner and mode (untrustedConfig), and reads the bytes from that
// handle, so a file put at the path after the check is never read (#2709).
// Read through ParseFileSettings or ReadInto, nothing reads the path again.
//
// #2709 review round 4: within a command's run, once initConfig has pinned
// the file (PinConfigFile), it returns that file, as read then, for the
// same search, and searches nothing.
func LoadConfigFile(explicit string) (*ConfigFile, string, error) {
	if cf, warning, ok := pinnedConfigFile(explicit); ok {
		return cf, warning, nil
	}
	return findConfigFile(explicit, theCwdSearch(), true)
}

// pinned is the config file a command's run loaded first (PinConfigFile),
// and the search it is of (#2709 review round 4).
var pinned struct {
	sync.Mutex
	set    bool
	search pinnedSearch
	found  Search
}

// pinnedSearch is what the result of a search depends on: the path the
// user named, the working directory, and the directories of SearchDirs.
type pinnedSearch struct {
	explicit, cwd, home, xdg string
}

// searchOf is the pinnedSearch a search for explicit is now.
func searchOf(explicit string) pinnedSearch {
	cwd, _ := os.Getwd()
	home, _ := os.UserHomeDir()
	return pinnedSearch{explicit: explicit, cwd: cwd, home: home, xdg: os.Getenv("XDG_CONFIG_HOME")}
}

// PinConfigFile is LoadConfigFile, which then returns the file it found,
// as it read it, or that it found none, to every reader of the same search
// (explicit, the working directory, the home directory and
// XDG_CONFIG_HOME) until UnpinConfigFile (#2709 review round 4). initConfig
// pins it for the run of a command, so viper's settings (the endpoint) and
// the settings the commands read (security.require_encryption), the check
// that the file can be read, and setup's, are of one file: each searched
// and opened again, a file put at the path in between was read by those
// after it. A search that fails pins nothing.
func PinConfigFile(explicit string) (*ConfigFile, string, error) {
	search := searchOf(explicit)
	found, err := searchConfigFile(explicit, theCwdSearch(), true)
	pinned.Lock()
	defer pinned.Unlock()
	pinned.set = err == nil
	pinned.search, pinned.found = search, found
	return found.File, found.warning(), err
}

// UnpinConfigFile ends PinConfigFile's pin: LoadConfigFile searches again.
// A command's run ends it, and a write of a config file (writeMerged).
func UnpinConfigFile() {
	pinned.Lock()
	defer pinned.Unlock()
	pinned.set, pinned.found = false, Search{}
}

// pinnedConfigFile is the pinned config file and its warning, when one is
// pinned for the search for explicit now (ok).
func pinnedConfigFile(explicit string) (cf *ConfigFile, warning string, ok bool) {
	s, ok := pinnedSearchResult(explicit)
	return s.File, s.warning(), ok
}

// pinnedSearchResult is the pinned search, when one is pinned for the
// search for explicit now (ok).
func pinnedSearchResult(explicit string) (Search, bool) {
	search := searchOf(explicit)
	pinned.Lock()
	defer pinned.Unlock()
	if !pinned.set || pinned.search != search {
		return Search{}, false
	}
	return pinned.found, true
}

// cwdSearch is how the search opens and checks a config file in the
// working directory: theCwdSearch, but in a test.
type cwdSearch struct {
	// open opens p with flag.
	open func(p string, flag int) (*os.File, error)
	// linkReason says why the symbolic link p, of which link is what
	// os.Lstat says, must not be followed, or "" when it may be
	// (linkReason).
	linkReason func(p string, link os.FileInfo) string
	// untrusted says why the file f, open, of which info is what f.Stat
	// says, must not be read, or "" when it may be (untrustedConfig).
	untrusted func(f *os.File, info os.FileInfo) string
}

// theCwdSearch is the cwdSearch of every search but a test's.
func theCwdSearch() cwdSearch {
	return cwdSearch{
		open:       func(p string, flag int) (*os.File, error) { return os.OpenFile(p, flag, 0) },
		linkReason: linkReason,
		untrusted:  untrustedConfig,
	}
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
// has (yamlExts, or none), from its bytes: v never opens the path. A value
// tagged !!bool is read by its spelling, as the settings read it (viperData,
// #2940).
func (cf *ConfigFile) ReadInto(v *viper.Viper) error {
	if cf.Err != nil {
		return cf.Err
	}
	if err := checkFloorData(cf.Path, cf.Data); err != nil { // #3166, as Settings refuses it
		return err
	}
	v.SetConfigType("yaml")
	return v.ReadConfig(bytes.NewReader(viperData(cf.Data)))
}

// findConfigFile is ResolveConfigFile, with each candidate in the working
// directory opened and checked as cwd has it (cwdSearch.candidate), and,
// with read, the one it finds read (LoadConfigFile). The others are opened
// with os.Open, and only to be read (openCandidate).
func findConfigFile(explicit string, cwd cwdSearch, read bool) (*ConfigFile, string, error) {
	s, err := searchConfigFile(explicit, cwd, read)
	return s.File, s.warning(), err
}

// Search is what the search for the config file found (#2897): the file it
// found, and each config file it found and didn't read, with why.
type Search struct {
	// File is the config file found, as LoadConfigFile returns it: nil for
	// none.
	File *ConfigFile
	// PassedOver are the config files the search found and didn't read, in
	// the order it found them, each with its warning.
	PassedOver []PassedOver
}

// PassedOver is a config file the search found and didn't read (#2897).
type PassedOver struct {
	// Path is the file's path, absolute when it is in the working directory.
	Path string
	// Skipped is whether it is a config file in the working directory the
	// search skipped, as others may have written it (#2709): it would have
	// been read otherwise. One that isn't is a file of another format than
	// YAML, or one another file is read in place of.
	Skipped bool
	// Warning is what the search says of it.
	Warning string
}

// warning is the search's warning: each PassedOver's, joined.
func (s Search) warning() string {
	w := make([]string, 0, len(s.PassedOver))
	for _, p := range s.PassedOver {
		w = append(w, p.Warning)
	}
	return strings.Join(w, "; ")
}

// LoadConfigSearch is LoadConfigFile, with the config files the search
// found and didn't read named one by one, each with its warning (#2897):
// config --validate counts each, where the joined warning was said on
// stderr alone, and its report said "Warnings: 0".
func LoadConfigSearch(explicit string) (Search, error) {
	if s, ok := pinnedSearchResult(explicit); ok {
		return s, nil
	}
	return searchConfigFile(explicit, theCwdSearch(), true)
}

// searchConfigFile is findConfigFile, with the files it passed over one by
// one.
func searchConfigFile(explicit string, cwd cwdSearch, read bool) (Search, error) {
	if explicit != "" {
		ext := strings.ToLower(filepath.Ext(explicit))
		if ext != "" && !isYAMLExt(ext) {
			return Search{}, fmt.Errorf("%w: %s (CargoShip reads YAML only: .yaml or .yml)", ErrUnsupportedConfigFormat, explicit)
		}
		// A path the user names is opened as named, without cwdOpenFlags: a
		// FIFO, such as a shell's <(...), is read as its writer writes it.
		cf := &ConfigFile{Path: explicit}
		if read {
			cf.Data, cf.Err = readConfig(explicit, os.Open)
		}
		return Search{File: cf}, nil
	}

	dirs, xdg, dotConfig := searchDirs()
	var s Search
	for _, dir := range dirs {
		for _, ext := range yamlExts {
			p := filepath.Join(dir, configBaseName+ext)
			var cf *ConfigFile
			var reason string
			var found bool
			if dir == "." {
				cf, reason, found = cwd.candidate(p, read)
			} else {
				cf, found = openCandidate(p, read)
			}
			if !found {
				continue
			}
			if reason != "" {
				s.PassedOver = append(s.PassedOver, PassedOver{Path: absPath(p), Skipped: true, Warning: skipWarning(p, reason)})
				continue
			}
			if dir == xdg {
				if other, w := shadowWarning(p, xdg, dotConfig); w != "" {
					s.PassedOver = append(s.PassedOver, PassedOver{Path: other, Warning: w})
				}
			}
			s.File = cf
			return s, nil
		}
	}
	// #2709 review round 6, 4: with a candidate skipped too, as no YAML
	// config is read. The search returned with the skips, so a
	// ~/.cargoship.toml was ignored without a word.
	if other, w := otherFormatWarning(dirs); w != "" {
		s.PassedOver = append(s.PassedOver, PassedOver{Path: absPath(other), Warning: w})
	}
	return s, nil
}

// otherFormatWarning is the warning the search gives when it reads no YAML
// config and one of dirs holds a .cargoship file of another format, the
// first it finds, p: "" for none.
func otherFormatWarning(dirs []string) (p, warning string) {
	for _, dir := range dirs {
		for _, ext := range otherExts {
			p := filepath.Join(dir, configBaseName+ext)
			if fileExists(p) {
				return p, fmt.Sprintf("ignoring %s: CargoShip reads YAML config only; convert it to %s",
					p, filepath.Join(dir, configBaseName+".yaml"))
			}
		}
	}
	return "", ""
}

// openCandidate looks for p, a config file the search looks for outside the
// working directory, and, with read, reads it: found is whether a file is
// there. One that is there but can't be read, as os.Stat finds it, is the
// one in use, and cf.Err says why, as before #2709, when the search stat'ed
// each candidate.
//
// Without read, p is only stat'ed, as before #2709: an open of a FIFO a
// daemon feeds would wait for it to write, and take what it wrote from the
// read that follows (#2709 review).
func openCandidate(p string, read bool) (cf *ConfigFile, found bool) {
	if !read {
		if !fileExists(p) {
			return nil, false
		}
		return &ConfigFile{Path: p}, true
	}
	f, err := os.Open(p)
	if err != nil {
		if !fileExists(p) {
			return nil, false
		}
		return &ConfigFile{Path: p, Err: err}, true
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	switch {
	case err != nil:
		return &ConfigFile{Path: p, Err: err}, true
	case info.IsDir():
		return nil, false
	}
	cf = &ConfigFile{Path: p}
	cf.Data, cf.Err = io.ReadAll(f)
	return cf, true
}

// candidate is openCandidate for p, a config file in the working
// directory, which is opened, read or not, to be checked: reason is why it
// must not be read (untrustedConfig), judged by the open handle, when it is
// there (found). With read, cf.Data is its bytes, read from that handle.
//
// #2709 review: a file that is there but can't be opened was skipped, as
// one whose owner couldn't be checked, so a file of the user's own that
// they can't read (mode 0200), with a security.require_encryption in it,
// was dropped with a warning, and config --validate passed it. Every
// reader failed on it before #2709, with ErrUnreadableConfig (#1349), and
// does again: its owner and mode are checked by its path then
// (unopenedReason), and one that passes is found, with cf.Err the open's
// error. One that fails is still skipped.
//
// #2709 review: the check was of the file the open reached, so a symbolic
// link someone else put there, to a file of the user's own, passed it, and
// setup and config --edit wrote through it. A symbolic link is followed now
// only when its own owner passes s.linkReason, and anything else is opened
// without following one (noFollowFlag). A file with more than one hard
// link is skipped (untrustedConfig), as it may be another of the user's
// files, linked there by someone else.
func (s cwdSearch) candidate(p string, read bool) (cf *ConfigFile, reason string, found bool) {
	link, err := os.Lstat(p)
	if err != nil {
		// #2709 review round 6, 3: not found, whatever the error, as
		// v0.54.0's fileExists had it. In a working directory the user
		// can't search, each candidate's Lstat failed, and counted as a
		// file found and skipped, so every command there warned twice of
		// files it can't read anyway: the open fails as the Lstat did.
		return nil, "", false
	}
	isLink := link.Mode()&fs.ModeSymlink != 0
	flag := cwdOpenFlags | noFollowFlag
	if isLink {
		if !fileExists(p) {
			return nil, "", false // it links to nothing, or to a directory
		}
		if reason := s.linkReason(p, link); reason != "" {
			return nil, reason, true
		}
		flag = cwdOpenFlags
	}
	f, err := s.open(p, flag)
	if err != nil {
		if !fileExists(p) {
			return nil, "", false
		}
		if reason := unopenedReason(p, link, err); reason != "" {
			return nil, reason, true
		}
		return &ConfigFile{Path: p, Err: err, cwd: true}, "", true
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	switch {
	case err != nil:
		return nil, fmt.Sprintf("CargoShip can't check its owner (%v)", err), true
	case info.IsDir():
		return nil, "", false
	case !info.Mode().IsRegular():
		return nil, "it isn't a regular file", true
	}
	// A link put in place of the one whose owner passed, before the open
	// followed it, or a link in place of a file where the open follows one
	// (Windows, where noFollowFlag is 0).
	if now, err := os.Lstat(p); err != nil || (now.Mode()&fs.ModeSymlink != 0) != isLink ||
		(isLink && !os.SameFile(link, now)) {
		return nil, "it changed while CargoShip checked it", true
	}
	if reason := s.untrusted(f, info); reason != "" {
		return nil, reason, true
	}
	// #2709 review round 4: and the path must reach the file opened, now.
	// Without this, nothing tied the handle to the path. A link to another
	// of the user's files put there for the open alone, then the file or
	// the user's own link put back, passed every check above: on Windows,
	// where the open follows a link, and on Unix, with a link of the
	// user's renamed aside and back. A file renamed over the path after
	// the open is skipped too, where the handle's was read.
	if reached, err := os.Stat(p); err != nil || !os.SameFile(info, reached) {
		return nil, "it changed while CargoShip checked it", true
	}
	cf = &ConfigFile{Path: p, cwd: true}
	if read {
		cf.Data, cf.Err = io.ReadAll(f)
	}
	return cf, "", true
}

// unopenedReason is why candidate must skip p, a config file in the working
// directory it couldn't open (openErr), of which link is what os.Lstat said
// before the open, judged by its path (untrustedPath): "" when it passes,
// and is still the file link was. A symbolic link's own owner passed
// before the open; the file it links to is judged.
func unopenedReason(p string, link os.FileInfo, openErr error) string {
	now, err := os.Lstat(p)
	if err != nil || now.Mode().Type() != link.Mode().Type() || !os.SameFile(link, now) {
		return "it changed while CargoShip checked it"
	}
	info := now
	if now.Mode()&fs.ModeSymlink != 0 {
		if info, err = os.Stat(p); err != nil {
			return fmt.Sprintf("CargoShip can't open it to check its owner (%v)", openErr)
		}
	}
	if !info.Mode().IsRegular() {
		return "it isn't a regular file"
	}
	return untrustedPath(p, info)
}

// checkedSettings are the settings of a skipped config file that the skip
// warning says to check before the file is made private, or its settings
// moved (#2898): anyone who could write to it may have changed them, and
// they choose the AWS account and region the commands use, how they encrypt
// data, the program an upload runs and the budgets, as
// docs/guides/config/files.md lists them. They named the bucket and the
// endpoint, which no command reads, and missed all of those but the KMS key
// and security.* (#2898 review, after #2912). #3020: and the storage class
// and SSE setting, which the commands read too. Every key the commands read
// (readKeys) is named here, but the magika keys other than binary_path,
// which choose how Magika runs (TestCheckedSettings_NameTheReadKeys_3020).
const checkedSettings = "its AWS profile and region, storage.default_storage_class, storage.kms_key_id, " +
	"storage.sse_encryption, security.*, magika.binary_path and cost_control.* settings"

// ownerCheck ends the reason the search skips a config file someone else
// owns (#2898).
const ownerCheck = "its owner may have set " + checkedSettings + ", so check them, then move its settings to " +
	"~/.cargoship.yaml if you trust them"

// linkAdvice ends the reason the search skips a symbolic link someone else
// owns for (linkReason).
const linkAdvice = ", and may link to one of your files: remove it, or make the link yourself if you trust the " +
	"file it links to"

// linksReason is why a config file in the working directory with n hard
// links must not be read, or "" when it may be (#2709 review).
func linksReason(n uint64) string {
	if n <= 1 {
		return ""
	}
	return fmt.Sprintf("it has %d hard links, and may be one of your files, linked there by someone else: if you "+
		"trust it, replace it with a copy of its own", n)
}

// ErrLinkedConfig is returned by a command that writes the config, setup
// or config --edit, for a config file in the working directory that is a
// link (#2709 review).
var ErrLinkedConfig = errors.New("setup and config --edit don't write a config file in the working directory " +
	"that is a link (#2709)")

// ErrSkippedConfig is the error setup and config --edit return when the
// search skipped a config file in the working directory, and found none
// before it (#2709 review round 10, 2).
var ErrSkippedConfig = errors.New("setup and config --edit don't write another config file while the search skips " +
	"the one in the working directory (#2709)")

// skippedCwdConfig returns ErrSkippedConfig, naming the file and why, when
// cwd, the search's check of the working directory, skips a config file
// there (cwdSearch.candidate): someone else's, one others or a group not
// the user's own can write to, or a link someone else owns.
//
// #2709 review round 10, 2: setup and config --edit dropped the search's
// warning, and wrote a new ~/.cargoship.yaml, which every later search
// finds first: the file the user meant to change was left as it was, and
// shadowed. A user who wants the home file names it (--output, --file).
func skippedCwdConfig(cwd cwdSearch) error {
	for _, ext := range yamlExts {
		p := filepath.Join(".", configBaseName+ext)
		if _, reason, found := cwd.candidate(p, false); found && reason != "" {
			return fmt.Errorf("%w: %s; fix it as that says, or name the file to write with --output (setup) or --file "+
				"(config --edit)", ErrSkippedConfig, skipWarning(p, reason))
		}
	}
	return nil
}

// refuseCwdLink returns ErrLinkedConfig when p, a config file the search
// found in the working directory, is a symbolic link or has more than one
// hard link (hardLinks): writing it would write the file it links to, which
// may be one of the user's other files, linked there by someone else. The
// search follows a symbolic link the user owns, so this refuses one of the
// user's own too.
func refuseCwdLink(p string) error {
	info, err := os.Lstat(p)
	if err != nil {
		return nil // the write finds what is wrong, or creates the file
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s is a symbolic link; edit the file it links to, or name that file with --output "+
			"(setup) or --file (config --edit)", ErrLinkedConfig, p)
	}
	if n := hardLinks(p, info); n > 1 {
		return fmt.Errorf("%w: %s has %d hard links; edit it by another of its names, or replace it with a copy "+
			"of its own", ErrLinkedConfig, p, n)
	}
	return nil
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
	p = absPath(p)
	return fmt.Sprintf("skipping %s: a config file in the working directory is read only when you own it and no one "+
		"else can write to it, and %s (#2709)", p, reason)
}

// absPath is p made absolute, or p when it can't be.
func absPath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

// WriteTarget returns the config file a command that writes the config (setup,
// config --edit) should write. It is explicit when given (YAML only, as for
// ResolveConfigFile); else the file ResolveConfigFile finds, so the change lands
// in the config in use (#982); else ~/.cargoship.yaml. Writing a new
// ~/.cargoship.yaml while another file was in use shadowed that file, since the
// home directory's .yaml is searched first.
//
// #2709 review: a file it finds in the working directory that is a link is
// refused, with ErrLinkedConfig (refuseCwdLink).
func WriteTarget(explicit string) (string, error) {
	cf, _, err := findConfigFile(explicit, theCwdSearch(), false)
	if err != nil {
		return "", err
	}
	if cf == nil {
		if err := skippedCwdConfig(theCwdSearch()); err != nil {
			return "", err
		}
		return homeConfig()
	}
	if cf.cwd {
		if err := refuseCwdLink(cf.Path); err != nil {
			return "", err
		}
	}
	return cf.Path, nil
}

// LoadWriteTarget is WriteTarget, with the file it returns read as
// LoadConfigFile reads it, from the handle the search checked (#2709): cf is
// nil when there is no file there yet. cf.WriteKeys writes it only while it
// holds what cf read. With no file found, a config file the search skips
// in the working directory is refused (skippedCwdConfig).
func LoadWriteTarget(explicit string) (path string, cf *ConfigFile, err error) {
	cf, _, err = LoadConfigFile(explicit)
	if err != nil {
		return "", nil, err
	}
	if cf != nil {
		if explicit != "" && errors.Is(cf.Err, fs.ErrNotExist) {
			return explicit, nil, nil
		}
		if cf.cwd {
			if err := refuseCwdLink(cf.Path); err != nil {
				return "", nil, err
			}
		}
		return cf.Path, cf, nil
	}
	if explicit == "" {
		if err := skippedCwdConfig(theCwdSearch()); err != nil {
			return "", nil, err
		}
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
