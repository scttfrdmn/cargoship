package config

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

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
		// The .bak isn't read, so whose it is warns of nothing.
		if _, err := writeFileAtomic(backup, old, mode, prior); err != nil {
			return "", fmt.Errorf("back up %s (left unchanged): %w", path, err)
		}
	}
	warning, err := writeFileAtomic(path, append(keepText, buf.Bytes()...), mode, prior)
	if err != nil {
		return backup, err
	}
	if warning != "" {
		// The file is written, so this isn't an error, and the writers
		// return nothing else: the warning goes to stderr, where the CLI's
		// go (#2709 review round 8, 2).
		fmt.Fprintf(os.Stderr, "Warning: %s\n", warning)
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
// owns, its security.require_encryption with it. Round 8, 2: where the
// filesystem doesn't let root give a file away, the file is written root's
// anyway, and the warning returned says so, and how to give it back.
func writeFileAtomic(path string, data []byte, mode fs.FileMode, prior os.FileInfo) (warning string, err error) {
	return writeFileAtomicAs(path, data, mode, prior, os.Geteuid(), os.Lchown)
}

// writeFileAtomicAs is writeFileAtomic run as euid, where chown changes a
// file's owner and group.
func writeFileAtomicAs(path string, data []byte, mode fs.FileMode, prior os.FileInfo, euid int,
	chown func(name string, uid, gid int) error) (warning string, err error) {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return "", fmt.Errorf("write %s: %w", path, err)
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
		return "", err
	}
	if err = f.Sync(); err != nil {
		return "", err
	}
	if err = f.Close(); err != nil {
		return "", err
	}
	if err = os.Chmod(tmp, mode); err != nil {
		return "", err
	}
	if warning, err = keepOwner(tmp, path, prior, euid, chown); err != nil {
		return "", err
	}
	return warning, os.Rename(tmp, path)
}

// ConfigEdit is an edit of a config file in place, as config --edit makes
// it: the editor edits the file itself, as v0.54.0's did (#2709 review
// round 8, 1). StartConfigEdit refuses a link in the working directory
// before the editor runs (LoadWriteTarget). Finish says, loudly, when the
// file became one while it ran, and checks what the editor saved.
//
// Rounds 6 and 7 had the editor edit a private copy, written back once it
// was valid, where others could change the file's directory. Each answer
// raised another problem: an editor that returns before you save, a sticky
// /tmp, a write-back that wasn't atomic. So it was dropped. What is left:
// in a directory others can create entries in, /tmp included, sticky or
// not, a link made there while the editor runs can send its save into
// another file of yours. #2765: so StartConfigEdit refuses a file in such
// a directory (sharedDirReason), and a path that resolves through a link
// in one: the path is resolved as the kernel resolves it, and each
// directory that holds a link it resolves through, the file's or a
// directory's, and the one the file ends in, is judged (sharedEditDir, the
// #2791 review, rounds 1 and 2). Only those directories are judged, not
// those above them, and by their mode and
// owner, not their ACLs (finding 2): macOS doesn't show an ACL entry in the
// mode at all, and Linux shows a named user's only through the group mask,
// which the group check judges by the directory's group, not that user. On
// Windows none is judged.
type ConfigEdit struct {
	// Path is the config file edited (LoadWriteTarget).
	Path string
	// Created is whether no file was at Path, so StartConfigEdit created it,
	// holding the initial text it was given.
	Created bool

	cwd bool
	// link is whether Path was a symbolic link when the edit started.
	link bool
	// prior is what os.Lstat said of Path when the edit started; nil for
	// none.
	prior os.FileInfo
	// data is the bytes the edit started from.
	data []byte
}

// ErrSharedConfigDir is the error config --edit returns for a config file
// in a directory others can create entries in (#2765).
var ErrSharedConfigDir = errors.New("config --edit doesn't open a config file in a directory others can create " +
	"entries in")

// quickReturn is how soon an editor that returns with the file unchanged
// may have returned before you saved: some editors run on after they
// return, unless told to wait (#2709 review round 7, 1).
const quickReturn = 2 * time.Second

// StartConfigEdit starts an edit of the config file LoadWriteTarget returns
// for explicit. One not there yet is created first, holding initial, as
// v0.54.0 created it, but 0600, as writeMerged writes one: it can hold an
// SMTP password or a webhook URL, and v0.54.0's 0644 let every user read it
// (#2709 review round 9, 4).
func StartConfigEdit(explicit, initial string) (*ConfigEdit, error) {
	return startConfigEdit(explicit, initial, createConfigFile)
}

// startConfigEdit is StartConfigEdit, creating a file not there yet with
// create (createConfigFile).
func startConfigEdit(explicit, initial string, create func(path string, data []byte) error) (*ConfigEdit, error) {
	path, cf, err := LoadWriteTarget(explicit)
	if err != nil {
		return nil, err
	}
	// #2765: before anything is created, or the editor runs.
	if file, dir, link, why := sharedEditDir(path); why != "" {
		where := path + " is in " + dir
		switch {
		case link:
			where = fmt.Sprintf("%s resolves through the link %s, which is in %s", path, file, dir)
		case file != path:
			where = fmt.Sprintf("%s resolves to %s, which is in %s", path, file, dir)
		}
		return nil, fmt.Errorf("%w: %s, and %s. A link made there while your editor runs can send its "+
			"save into another file of yours (https://github.com/scttfrdmn/cargoship/issues/2765). Move the file to "+
			"a directory only you can write to and edit it there, or open it in your editor yourself",
			ErrSharedConfigDir, where, why)
	}
	e := &ConfigEdit{Path: path, Created: cf == nil}
	if cf != nil {
		e.cwd, e.data = cf.cwd, cf.Data
	}
	if li, err := os.Lstat(path); err == nil {
		e.link, e.prior = li.Mode()&fs.ModeSymlink != 0, li
	}
	if e.Created {
		e.data = []byte(initial)
		if err := create(path, e.data); err != nil {
			return nil, err
		}
	}
	return e, nil
}

// maxEditLinks is how many links sharedEditDir follows from the path named,
// as many as Linux's path resolution follows.
const maxEditLinks = 40

// sharedEditDir resolves path as the kernel does, component by component,
// and returns the first directory that others can create entries in
// (sharedDirReason) of those it judges: each that holds a link the path
// resolves through, and the directory of the file it ends at, which the
// editor saves into. file is the link or the file in that directory, link
// whether it is a link, and why "" for none (#2765).
//
// The #2791 review, round 1, finding 1: only path's own directory was
// judged, the link's, while the editor saves where the link leads. Round 2:
// a link the path resolves through as a directory, ~/cfg in
// ~/cfg/cargoship.yaml, was followed by os.Stat unjudged, so another
// user's link in /tmp it led through could be repointed while the editor
// ran; and a relative target was cleaned lexically, so in
// sub/../cargoship.yaml, sub a link to /tmp/d, the .. was taken in the
// directory sub is in, not in /tmp/d's, where the kernel takes it. So the
// path is resolved as the kernel resolves it: a ".." is taken in the
// directory resolved so far, a link's target is resolved in its stead, its
// directory judged first, and an entry that isn't there ends the
// resolution, as nothing below it can be a link. A chain of more than
// maxEditLinks links, or an entry or a link that can't be read, is refused:
// where the editor saves can't be told. The directories above those it
// judges are not judged.
func sharedEditDir(path string) (file, dir string, link bool, why string) {
	// Not filepath.Abs, which cleans the path lexically: a relative path is
	// resolved from the working directory, whose path EvalSymlinks gives
	// without links, so a ".." in it is the kernel's.
	vol := filepath.VolumeName(path)
	resolved := vol + string(filepath.Separator)
	if !filepath.IsAbs(path) {
		wd, err := os.Getwd()
		if err == nil {
			wd, err = filepath.EvalSymlinks(wd)
		}
		if err != nil {
			return path, ".", false, fmt.Sprintf("CargoShip can't tell where your editor saves it (%v)", err)
		}
		vol, resolved = filepath.VolumeName(wd), wd
	}
	queue := pathComponents(path[len(filepath.VolumeName(path)):])
	for hops := 0; len(queue) > 0; {
		c := queue[0]
		queue = queue[1:]
		switch c {
		case ".":
			continue
		case "..":
			resolved = filepath.Dir(resolved)
			continue
		}
		next := filepath.Join(resolved, c)
		li, err := os.Lstat(next)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			resolved = filepath.Join(append([]string{next}, queue...)...)
			queue = nil
		case err != nil:
			return next, resolved, false, fmt.Sprintf("CargoShip can't tell where your editor saves it (%v)", err)
		case li.Mode()&fs.ModeSymlink != 0:
			if why := sharedDirReason(resolved); why != "" {
				return next, resolved, true, why
			}
			if hops++; hops > maxEditLinks {
				return next, resolved, true, fmt.Sprintf("CargoShip doesn't follow a chain of more than %d links to "+
					"tell where your editor saves", maxEditLinks)
			}
			target, err := os.Readlink(next)
			if err != nil {
				return next, resolved, true, fmt.Sprintf("CargoShip can't read the link to tell where your editor "+
					"saves (%v)", err)
			}
			if filepath.IsAbs(target) || filepath.VolumeName(target) != "" {
				v := filepath.VolumeName(target)
				if v == "" {
					v = vol
				}
				resolved, target = v+string(filepath.Separator), target[len(filepath.VolumeName(target)):]
			}
			queue = append(pathComponents(target), queue...)
		default:
			resolved = next
		}
	}
	if dir := filepath.Dir(resolved); dir != resolved {
		if why := sharedDirReason(dir); why != "" {
			return resolved, dir, false, why
		}
	}
	return "", "", false, ""
}

// pathComponents returns the names in p, a path, in order, without the
// empty ones its separators leave.
func pathComponents(p string) []string {
	return strings.FieldsFunc(p, func(r rune) bool { return r < 0x80 && os.IsPathSeparator(uint8(r)) })
}

// createConfigFile creates path, a config file that wasn't there when the
// command looked, holding data, 0600, only where nothing is now (O_EXCL),
// as WriteNewConfigKeys writes one only while none is there.
//
// #2709 review round 10, 1: os.WriteFile followed a link at path, so a
// dangling one had the example written where it points, and truncated a
// file another process made since the command looked for one.
func createConfigFile(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	switch {
	case errors.Is(err, fs.ErrExist):
		if li, lerr := os.Lstat(path); lerr == nil && li.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symbolic link to a file that isn't there, so it was left unchanged: name the "+
				"file it links to, or remove the link", path)
		}
		return fmt.Errorf("%s was created after the command looked for it, so it was left unchanged; run the "+
			"command again", path)
	case err != nil:
		return fmt.Errorf("failed to create config file: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("failed to create config file %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("failed to create config file %s: %w", path, err)
	}
	return nil
}

// Finish finishes the edit, once the editor returned, took after it
// started. It checks that Path didn't become a link while the editor ran
// (stillThere), that commands run in the working directory don't skip it
// (skipped), and the file as every command reads a config
// (CheckConfigFile). It returns a note to warn of when the editor returned
// quickly with the file unchanged: an editor that runs on after it returns
// leaves your save unchecked.
func (e *ConfigEdit) Finish(took time.Duration) (note string, err error) {
	if err := e.stillThere(); err != nil {
		return "", err
	}
	// #2709 review round 9, 3: CheckConfigFile reads Path as named, without
	// the working directory's checks, so a file the editor saved where
	// others, or a group not the user's own, can write to it was "saved and
	// validated", and every command run there then skipped it.
	if why := e.skipped(); why != "" {
		return "", fmt.Errorf("%s was saved, but commands run in this directory will skip it: %s", e.Path, why)
	}
	// #2709 review round 5: what the editor saved, not the file as the run
	// read it first (PinConfigFile).
	UnpinConfigFile()
	if err := CheckConfigFile(e.Path); err != nil {
		return "", fmt.Errorf("the edited configuration %s is not valid, and was left as saved: %w (fix it, then run "+
			"'cargoship config --edit' or 'cargoship config --validate')", e.Path, err)
	}
	if took >= quickReturn {
		return "", nil
	}
	if now, err := os.ReadFile(e.Path); err != nil || !bytes.Equal(now, e.data) {
		return "", nil
	}
	return fmt.Sprintf("the editor returned %s after it started, with %s unchanged: if it runs on after it "+
		"returns, what you save isn't checked, so run cargoship config --validate once you have saved",
		took.Round(time.Millisecond), e.Path), nil
}

// skipped says why commands run in the working directory would skip Path,
// a config file there, as the search would (cwdSearch.candidate), or as a
// run without sudo would once the editor, run with sudo, left it root's
// (rootTookReason): "" when none would, and for a file elsewhere.
func (e *ConfigEdit) skipped() string {
	if !e.cwd {
		return ""
	}
	if _, why, found := theCwdSearch().candidate(e.Path, false); found && why != "" {
		return why
	}
	now, err := os.Lstat(e.Path)
	if err != nil || e.prior == nil {
		return ""
	}
	return rootTookReason(e.Path, e.prior, now, os.Geteuid())
}

// stillThere says, loudly, when Path became a link while the editor ran, so
// the editor's save may have gone into the file it links to: in the working
// directory, a symbolic or hard link (refuseCwdLink), and elsewhere a
// symbolic link where there was none. The file being another than it was
// isn't one: an editor that saves a new file and renames it over the old,
// as vim does by default, makes it so.
func (e *ConfigEdit) stillThere() error {
	if e.cwd {
		if err := refuseCwdLink(e.Path); err != nil {
			return fmt.Errorf("%s became a link while you edited it, so your editor may have saved into the file it "+
				"links to; check that file: %w", e.Path, err)
		}
		return nil
	}
	if li, err := os.Lstat(e.Path); err == nil && !e.link && li.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%s became a symbolic link while you edited it, so your editor may have saved into the file "+
			"it links to; check that file", e.Path)
	}
	return nil
}
