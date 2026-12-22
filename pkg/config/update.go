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

	"gopkg.in/yaml.v3"
)

// ReadConfigFile returns the defaults overlaid with the settings in the YAML file
// at path. Unlike Manager.LoadConfig it doesn't validate the result.
func ReadConfigFile(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	cfg := DefaultConfig()
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return cfg, nil
}

// WriteConfigSections writes the named top-level sections of cfg into the YAML
// file at path, leaving everything else in the file as it was (#909).
//
// A section is merged key by key into the existing one, so keys the Config
// struct doesn't know, other top-level sections (cost_control budgets, alert
// settings) and the comments on them survive. Rewriting the whole file from the
// struct, as setup used to through SaveConfig, dropped all of those. The same
// class of loss was #891.
//
// When the file exists its previous contents are kept at path+".bak", which is
// returned. The new contents are written to a temporary file and renamed into
// place, keeping the file's mode; a new file is created 0600.
//
// A path that is a symlink is written through: the file it points to is the
// one updated, and backed up beside it (#982). Renaming over the link itself
// replaced a dotfile manager's symlink with a regular file and left the real
// config stale.
func WriteConfigSections(path string, cfg *Config, sections []string) (backup string, err error) {
	var full yaml.Node
	if err := full.Encode(cfg); err != nil {
		return "", fmt.Errorf("encode config: %w", err)
	}
	want := make(map[string]bool, len(sections))
	for _, s := range sections {
		want[s] = true
	}
	return writeMerged(path, &full, want, "", nil)
}

// WriteConfigKeys sets each dotted key in keys (aws.region, storage.kms_key_id)
// to its value in the YAML file at path, and leaves every other key, section
// and comment as it was, exactly as WriteConfigSections does (backup, mode,
// symlinks). setup writes only the keys the user chose this way (#989), so a
// new config holds nothing CargoShip doesn't read. A new file starts with
// header as a comment.
func WriteConfigKeys(path string, keys map[string]string, header string) (backup string, err error) {
	return writeConfigKeys(path, keys, header, nil)
}

// WriteKeys is WriteConfigKeys for cf, the config file LoadWriteTarget
// read: it refuses, writing nothing, when the file at cf.Path no longer
// holds the bytes cf read (#2709). setup merges its answers into the file
// whose owner and mode the search checked and whose values it showed, not
// into one put at the path since.
func (cf *ConfigFile) WriteKeys(keys map[string]string, header string) (backup string, err error) {
	if cf.Err != nil {
		return "", fmt.Errorf("read %s: %w", cf.Path, cf.Err)
	}
	return writeConfigKeys(cf.Path, keys, header, cf)
}

// WriteNewConfigKeys is WriteConfigKeys for a config file that wasn't
// there when the command looked, as LoadWriteTarget found none at path: it
// refuses, writing nothing, when one is there now (#2709 review). setup
// creates the file with its answers alone, and doesn't merge them into a
// file put at the path since, which it never read or showed.
func WriteNewConfigKeys(path string, keys map[string]string, header string) (backup string, err error) {
	return writeConfigKeys(path, keys, header, &ConfigFile{Path: path, absent: true})
}

// writeConfigKeys is WriteConfigKeys, and, with read set, WriteKeys and
// WriteNewConfigKeys.
func writeConfigKeys(path string, keys map[string]string, header string, read *ConfigFile) (string, error) {
	var full yaml.Node
	if err := full.Encode(nestKeys(keys)); err != nil {
		return "", fmt.Errorf("encode config keys: %w", err)
	}
	want := map[string]bool{}
	for key := range keys {
		top, _, _ := strings.Cut(key, ".")
		want[top] = true
	}
	return writeMerged(path, &full, want, header, read)
}

// nestKeys turns dotted keys into nested maps: {"aws.region": "x"} becomes
// {"aws": {"region": "x"}}.
func nestKeys(keys map[string]string) map[string]any {
	root := make(map[string]any, len(keys))
	for key, value := range keys {
		m := root
		parts := strings.Split(key, ".")
		for _, p := range parts[:len(parts)-1] {
			next, ok := m[p].(map[string]any)
			if !ok {
				next = map[string]any{}
				m[p] = next
			}
			m = next
		}
		m[parts[len(parts)-1]] = value
	}
	return root
}

// writeMerged merges the top-level keys of full that want names into the YAML
// file at path and writes it back, keeping a backup. header is the comment a
// new file starts with ("" for none). With read, the file must hold what read
// read (WriteKeys), or, for one read found absent, still be absent
// (WriteNewConfigKeys). One read in the working directory is written only
// while it isn't a link (refuseCwdLink, #2709 review).
func writeMerged(path string, full *yaml.Node, want map[string]bool, header string,
	read *ConfigFile) (backup string, err error) {
	if read != nil && read.cwd {
		if err := refuseCwdLink(path); err != nil {
			return "", err
		}
	}
	path, err = followSymlinks(path)
	if err != nil {
		return "", err
	}

	mode := fs.FileMode(0o600)
	var prior os.FileInfo
	old, err := os.ReadFile(path)
	switch {
	case err == nil:
		if fi, serr := os.Stat(path); serr == nil {
			mode, prior = fi.Mode().Perm(), fi
		}
	case errors.Is(err, fs.ErrNotExist):
		old = nil
	default:
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	switch {
	case read == nil:
	case read.absent && old != nil:
		return "", fmt.Errorf("%s was created after the command looked for it, so it was left unchanged; run the "+
			"command again", path)
	case !read.absent && (old == nil || !bytes.Equal(old, read.Data)):
		return "", fmt.Errorf("%s changed after it was read, so it was left unchanged; run the command again", path)
	}

	var doc yaml.Node
	if len(bytes.TrimSpace(old)) > 0 {
		if err := yaml.Unmarshal(old, &doc); err != nil {
			return "", fmt.Errorf("parse %s (left unchanged): %w", path, err)
		}
	}
	// A file of only comments (the commented-out example) parses to no
	// document; its text is kept above the new keys.
	var keepText []byte
	if doc.Kind == 0 || (doc.Kind == yaml.DocumentNode && len(doc.Content) == 0) {
		if len(bytes.TrimSpace(old)) > 0 {
			keepText = append(bytes.TrimRight(old, "\n"), '\n')
		}
		doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
		if old == nil {
			doc.HeadComment = header
		}
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return "", fmt.Errorf("%s is not a YAML mapping (left unchanged)", path)
	}
	top := doc.Content[0]
	for i := 0; i+1 < len(full.Content); i += 2 {
		if want[full.Content[i].Value] {
			mergeKey(top, full.Content[i], full.Content[i+1])
		}
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return "", fmt.Errorf("encode %s: %w", path, err)
	}
	if err := enc.Close(); err != nil {
		return "", fmt.Errorf("encode %s: %w", path, err)
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create %s: %w", dir, err)
	}
	if old != nil {
		backup = path + ".bak"
		if err := writeFileAtomic(backup, old, mode, prior); err != nil {
			return "", fmt.Errorf("back up %s (left unchanged): %w", path, err)
		}
	}
	if err := writeFileAtomic(path, append(keepText, buf.Bytes()...), mode, prior); err != nil {
		return backup, err
	}
	UnpinConfigFile() // a reader after this reads what was written (#2709 review round 4)
	return backup, nil
}

// mergeKey sets key to val in the mapping node m. A mapping merges into an
// existing mapping key by key; anything else replaces the old value, keeping its
// comments. A key matches whatever its case, as the file is read (#1614): an
// existing Storage: section got a second, storage:, section, and viper read
// the old value. Case is folded as the readers fold it, with strings.ToLower
// (#1769 review): strings.EqualFold also takes ſ (U+017F) for s, and wrote
// storage keys into an ſtorage: section neither reader reads as storage.
func mergeKey(m, key, val *yaml.Node) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		//lint:ignore SA6005 the readers fold with strings.ToLower, which EqualFold doesn't match
		if strings.ToLower(m.Content[i].Value) != strings.ToLower(key.Value) { //nolint:staticcheck // as above
			continue
		}
		old := m.Content[i+1]
		if old.Kind == yaml.MappingNode && val.Kind == yaml.MappingNode {
			for j := 0; j+1 < len(val.Content); j += 2 {
				mergeKey(old, val.Content[j], val.Content[j+1])
			}
			return
		}
		if val.HeadComment == "" {
			val.HeadComment = old.HeadComment
		}
		if val.LineComment == "" {
			val.LineComment = old.LineComment
		}
		if val.FootComment == "" {
			val.FootComment = old.FootComment
		}
		m.Content[i+1] = val
		return
	}
	m.Content = append(m.Content, key, val)
}

// maxSymlinkHops bounds followSymlinks, so a link loop is an error, not a hang.
const maxSymlinkHops = 40

// followSymlinks returns the file path names: path itself when it is not a
// symlink (or doesn't exist yet), else the file the link points to, through any
// chain of links. A dangling link names the file to create. Only the file's own
// links are followed, so the directories in the path are left as given.
func followSymlinks(path string) (string, error) {
	for range maxSymlinkHops {
		fi, err := os.Lstat(path)
		if err != nil || fi.Mode()&fs.ModeSymlink == 0 {
			return path, nil
		}
		dest, err := os.Readlink(path)
		if err != nil {
			return "", fmt.Errorf("read link %s: %w", path, err)
		}
		if !filepath.IsAbs(dest) {
			dest = filepath.Join(filepath.Dir(path), dest)
		}
		path = dest
	}
	return "", fmt.Errorf("resolve %s: too many levels of symbolic links", path)
}

// writeFileAtomic writes data to a temporary file beside path and renames it into
// place, so a failure never leaves a half-written file. The file gets mode,
// and the owner and group of the config file of which prior is what Stat
// said, the one it replaces, when there is one (keepOwner).
//
// #2709 review round 7, 2: the file renamed into place was the writer's, so
// sudo cargoship setup in the user's project gave its ./.cargoship.yaml to
// root, and every later run without sudo skipped it, as a file another user
// owns, its security.require_encryption with it.
func writeFileAtomic(path string, data []byte, mode fs.FileMode, prior os.FileInfo) error {
	return writeFileAtomicAs(path, data, mode, prior, os.Geteuid(), os.Lchown)
}

// writeFileAtomicAs is writeFileAtomic run as euid, where chown changes a
// file's owner and group.
func writeFileAtomicAs(path string, data []byte, mode fs.FileMode, prior os.FileInfo, euid int,
	chown func(name string, uid, gid int) error) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
			err = fmt.Errorf("write %s: %w", path, err)
		}
	}()
	if _, err = f.Write(data); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Chmod(tmp, mode); err != nil {
		return err
	}
	if err = keepOwner(tmp, prior, euid, chown); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ConfigEdit is an edit of a config file through a private copy, as config
// --edit makes it (#2709 review round 6, 2). The editor edits the copy, and
// only a copy the commands read (CheckConfigFile) is written to the file,
// and only while it is the file the edit started from (Finish). The editor
// edited the file itself, so a link put at ./.cargoship.yaml after the
// command checked it was followed by the editor's save, into the file it
// links to.
type ConfigEdit struct {
	// Path is the config file edited (LoadWriteTarget).
	Path string
	// Copy is the private copy the editor edits, in a directory of its own
	// that only the user can open.
	Copy string
	// Created is whether no file was at Path, so the copy holds the
	// initial text StartConfigEdit was given.
	Created bool

	dir string
	cwd bool
	// data is the bytes the edit started from, and before the file Path
	// named then (editedFile), nil when Created.
	data   []byte
	before os.FileInfo
}

// editOpenFlags are the flags writeBack opens the file it writes an edit to
// with: as the search opens a config file in the working directory
// (cwdOpenFlags, where os.O_RDONLY is 0), for writing too, and without
// following a link put there (noFollowFlag).
const editOpenFlags = cwdOpenFlags | os.O_RDWR | noFollowFlag

// editedFile is what os.SameFile compares of the file path names, through
// its own links (followSymlinks): the stat of a handle open on it. On
// Windows, os.Stat reads the file ID only once os.SameFile asks for it, by
// the path, so it would be of whatever is there by then.
func editedFile(path string) (os.FileInfo, error) {
	target, err := followSymlinks(path)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(target, cwdOpenFlags|noFollowFlag, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return f.Stat()
}

// StartConfigEdit starts an edit of the config file LoadWriteTarget returns
// for explicit: its copy holds the file's bytes, as the search read them, or
// initial when there is no file there yet. A file that can't be read, or
// isn't a regular file, isn't edited.
func StartConfigEdit(explicit, initial string) (*ConfigEdit, error) {
	path, cf, err := LoadWriteTarget(explicit)
	if err != nil {
		return nil, err
	}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	e := &ConfigEdit{Path: path, Created: cf == nil}
	data := []byte(initial)
	if cf != nil {
		if cf.Err != nil {
			return nil, fmt.Errorf("read %s: %w", path, cf.Err)
		}
		before, err := editedFile(path)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
		if !before.Mode().IsRegular() {
			return nil, fmt.Errorf("%s isn't a regular file, so config --edit doesn't edit it", path)
		}
		e.cwd, e.data, e.before, data = cf.cwd, cf.Data, before, cf.Data
	}
	e.dir, err = os.MkdirTemp("", "cargoship-edit-")
	if err != nil {
		return nil, fmt.Errorf("make a private copy of %s: %w", path, err)
	}
	e.Copy = filepath.Join(e.dir, filepath.Base(path))
	if err := os.WriteFile(e.Copy, data, 0o600); err != nil {
		e.Discard()
		return nil, fmt.Errorf("make a private copy of %s: %w", path, err)
	}
	return e, nil
}

// Discard removes the copy, and with it the edit.
func (e *ConfigEdit) Discard() {
	_ = os.RemoveAll(e.dir) // best effort: a copy left behind is in a directory only the user can open
}

// Finish checks the copy as every command reads a config (CheckConfigFile),
// writes it to Path, and removes the copy. It writes nothing when the copy
// isn't valid, or Path isn't the file the edit started from: one in the
// working directory that is a link now (refuseCwdLink), another file than
// it was (os.SameFile), one whose bytes changed, or a file where there was
// none. The copy is kept then, and the error names it. A copy that holds
// the bytes the file does is checked, and nothing is written.
func (e *ConfigEdit) Finish() error {
	if err := CheckConfigFile(e.Copy); err != nil {
		return e.kept(fmt.Errorf("the edited configuration is not valid, so %s was left unchanged: %w", e.Path, err))
	}
	edited, err := os.ReadFile(e.Copy)
	if err != nil {
		return e.kept(fmt.Errorf("read the edited configuration, so %s was left unchanged: %w", e.Path, err))
	}
	if err := e.writeBack(edited); err != nil {
		return e.kept(err)
	}
	UnpinConfigFile() // a reader after this reads what was written
	e.Discard()
	return nil
}

// kept is err, saying where the edit is kept.
func (e *ConfigEdit) kept(err error) error {
	return fmt.Errorf("%w; your edit is kept at %s", err, e.Copy)
}

// writeBack writes edited to Path, while it is the file the edit started
// from (Finish): into that file, through a handle opened without following
// a link (editOpenFlags) and checked to be it, so the file keeps its owner,
// mode and links. Renamed over by a new file, as the other writers here
// write (writeFileAtomic), a file sudo cargoship config --edit wrote became
// root's, which a run without sudo skips. A file the edit creates is
// created only where nothing is, not even a link. An edit that changed
// nothing is checked the same way, through a handle that only reads.
func (e *ConfigEdit) writeBack(edited []byte) error {
	if e.cwd {
		if err := refuseCwdLink(e.Path); err != nil {
			return err
		}
	}
	path, err := followSymlinks(e.Path)
	if err != nil {
		return err
	}
	if e.Created {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		switch {
		case errors.Is(err, fs.ErrExist):
			return fmt.Errorf("%s was created while you edited it, so it was left unchanged", e.Path)
		case err != nil:
			return fmt.Errorf("create %s: %w", e.Path, err)
		}
		return writeEdit(f, e.Path, edited)
	}
	flag := editOpenFlags
	if bytes.Equal(edited, e.data) {
		// Nothing to write, so the file is opened only to check it, and
		// one that is read-only is left as v0.54.0 left it, not refused.
		flag = cwdOpenFlags | noFollowFlag
	}
	f, err := os.OpenFile(path, flag, 0)
	if err != nil {
		return fmt.Errorf("%s can't be opened, so it was left unchanged: %w", e.Path, err)
	}
	now, err := f.Stat()
	switch {
	case err != nil:
		_ = f.Close()
		return fmt.Errorf("%s can't be checked, so it was left unchanged: %w", e.Path, err)
	case !os.SameFile(e.before, now):
		_ = f.Close()
		return fmt.Errorf("%s is another file than when you started editing it, so it was left unchanged", e.Path)
	}
	current, err := io.ReadAll(f)
	switch {
	case err != nil:
		_ = f.Close()
		return fmt.Errorf("%s can't be checked, so it was left unchanged: %w", e.Path, err)
	case !bytes.Equal(current, e.data):
		_ = f.Close()
		return fmt.Errorf("%s changed while you edited it, so it was left unchanged", e.Path)
	case bytes.Equal(edited, e.data):
		return f.Close()
	}
	return writeEdit(f, e.Path, edited)
}

// writeEdit writes edited over what file f, open on the config file path
// names, holds, and closes f.
func writeEdit(f *os.File, path string, edited []byte) error {
	_, err := f.WriteAt(edited, 0)
	if err == nil {
		err = f.Truncate(int64(len(edited)))
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("write %s, which may be partly written now: %w", path, err)
	}
	return nil
}
