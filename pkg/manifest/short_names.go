package manifest

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"unicode/utf8"
)

// #2071: an NTFS volume that generates 8.3 short names gives a file whose
// name isn't a valid 8.3 name a second name, its alias: LongFileName.txt is
// also LONGFI~1.TXT, and a file opened by either name is the one file. A
// Linux or macOS source can hold LongFileName.txt and a file literally named
// LONGFI~1.TXT as two files. A restore to such a volume that wrote the long
// one first then wrote the other over it, through its alias, and counted
// both restored.

// shortNameExtra are the characters, besides A-Z and 0-9, an 8.3 short name
// may hold.
const shortNameExtra = "$%'-_@~`!(){}^#&"

// shortNameChar reports whether r may stand in an 8.3 short name, in either
// case: NTFS compares names without case.
func shortNameChar(r rune) bool {
	return r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' ||
		strings.ContainsRune(shortNameExtra, r)
}

// splitAtDot splits name at its last dot into base and extension; dotted is
// whether it has one.
func splitAtDot(name string) (base, ext string, dotted bool) {
	i := strings.LastIndexByte(name, '.')
	if i < 0 {
		return name, "", false
	}
	return name[:i], name[i+1:], true
}

// fitsShort reports whether name is a valid 8.3 name, which NTFS gives no
// alias of the ~ form: a base of 1 to 8 characters, at most one dot, an
// extension of 1 to 3 after it, and only characters a short name may hold.
func fitsShort(name string) bool {
	base, ext, dotted := splitAtDot(name)
	if base == "" || len(base) > 8 || len(ext) > 3 || dotted && ext == "" {
		return false
	}
	for _, r := range base + ext {
		if !shortNameChar(r) {
			return false
		}
	}
	return true
}

// aliasForm splits name, when it has the form of an NTFS alias, a valid 8.3
// name whose base ends in ~ and 1 to 6 digits (LONGFI~1.TXT), into the part
// of its base before the ~, those digits and its extension, upper-cased.
func aliasForm(name string) (prefix, digits, ext string, ok bool) {
	if !fitsShort(name) {
		return "", "", "", false
	}
	base, ext, _ := splitAtDot(name)
	i := strings.LastIndexByte(base, '~')
	if i < 0 || i == len(base)-1 || len(base)-i-1 > 6 {
		return "", "", "", false
	}
	digits = base[i+1:]
	if strings.Trim(digits, "0123456789") != "" {
		return "", "", "", false
	}
	return strings.ToUpper(base[:i]), digits, strings.ToUpper(ext), true
}

// aliasBasis is what NTFS makes long's alias from: its base and extension,
// upper-cased, without the characters it drops (spaces, and dots but the
// last), and with _ for one a short name can't hold (+ , ; = [ ]). A
// character beyond ASCII, which NTFS maps through the OEM code page, may come
// out as itself, as _, or as two bytes, so it is a ? here, which matches
// whatever follows (basisMatch). A name whose base is only such characters,
// as .gitignore's is, is named by its extension (GITIGN~1).
func aliasBasis(long string) (base, ext string) {
	b, e, _ := splitAtDot(long)
	base, ext = shortBasis(b), shortBasis(e)
	if base == "" {
		return ext, ""
	}
	return base, ext
}

func shortBasis(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == ' ' || r == '.':
		case r >= utf8.RuneSelf:
			b.WriteByte('?')
		case shortNameChar(r):
			b.WriteString(strings.ToUpper(string(r)))
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// basisMatch reports whether got, part of an alias, is want, the part of an
// aliasBasis NTFS makes it from: equal, or equal up to a ? in want.
func basisMatch(got, want string) bool {
	for i := 0; i < len(want); i++ {
		if want[i] == '?' {
			return true
		}
		if i >= len(got) || got[i] != want[i] {
			return false
		}
	}
	return len(got) == len(want)
}

// mayAlias reports whether NTFS may give long, a name that isn't a valid 8.3
// name, the alias short, as far as the two names can tell (#2071). NTFS
// makes an alias from long's aliasBasis: the first six characters of its
// base, a ~ and a number (~1 to ~4; with a longer number, fewer characters),
// and the first three of its extension. Past four such names in a directory,
// it makes one from the first two characters of the base, four hex digits of
// a hash of the whole name, a ~ and a number. The hash can't be told from
// the names, so a stored name of that form is matched by its first two
// characters and its extension only: it may refuse a pair NTFS would keep
// apart, never merge one.
func mayAlias(long, short string) bool {
	if fitsShort(long) {
		return false
	}
	prefix, digits, ext, ok := aliasForm(short)
	if !ok {
		return false
	}
	base, longExt := aliasBasis(long)
	if !basisMatch(ext, longExt[:min(3, len(longExt))]) {
		return false
	}
	if basisMatch(prefix, base[:min(len(base), 7-len(digits), 6)]) {
		return true
	}
	n := min(len(base), 2)
	return len(prefix) == n+4 && strings.Trim(prefix[n:], "0123456789ABCDEF") == "" && basisMatch(prefix[:n], base[:n])
}

// storedName is a name an output path holds, at one level, and the stored
// path of a file restored under it, or "" for restoreTempName.
type storedName struct{ name, stored string }

// restoreTempName stands for the restore's own temporary files, as one of
// their names (createAtomic): a file is written as one beside where it goes,
// and a member with copies is spooled to one at the top (spoolMember). One
// waits there, finished, while files are committed beside it: a file with no
// checksum of its own is held until its chunk is proven (#978). Each gets an
// alias too, CARGOS~N.TMP, or CA????~N.TMP past four, whatever its hex, and a
// stored file of that name committed meanwhile replaced the waiting one
// through its alias (#2093 review, L1).
const restoreTempName = restoreTempPrefix + "000000000000000000000000.tmp"

// shortAliasPairs finds, among outputs, each output's path relative to the
// destination, in slash form, by the stored path of its file, the names in
// one directory NTFS may open as one, by the alias it gives the longer
// (mayAlias). Each pair is the alias-form name's and the other's, with a
// stored path under each. Names are compared without case, as NTFS compares
// them: upcased by its table (upcase). The top, and each directory an
// output is restored into, also holds the restore's temporary files
// (restoreTempName), paired with no stored path.
//
// #2235 item 2: they were compared lower-cased (strings.ToLower), which maps
// the Kelvin sign to k and İ to i, two names each on NTFS (#2192). So two
// directories were taken for one, and a pair of names across them refused a
// restore that NTFS writes. Of two such names in one directory, one was
// dropped, and with it any pair it is in.
func shortAliasPairs(outputs map[string]string) [][2]storedName {
	children := map[string]map[string]storedName{} // a directory's names, by their upcase
	temps := map[string]bool{"": true}             // the directories a temporary file is written in
	for _, stored := range slices.Sorted(maps.Keys(outputs)) {
		parts := strings.Split(outputs[stored], "/")
		dir := ""
		for i, name := range parts {
			if i == len(parts)-1 {
				temps[dir] = true
			}
			names := children[dir]
			if names == nil {
				names = map[string]storedName{}
				children[dir] = names
			}
			up := upcase(name)
			if _, seen := names[up]; !seen {
				names[up] = storedName{name, stored}
			}
			dir = path.Join(dir, up)
		}
	}
	var pairs [][2]storedName
	for _, dir := range slices.Sorted(maps.Keys(children)) {
		names := children[dir]
		keys := slices.Sorted(maps.Keys(names))
		for _, k := range keys {
			short := names[k]
			if _, _, _, ok := aliasForm(short.name); !ok {
				continue
			}
			for _, l := range keys {
				if long := names[l]; mayAlias(long.name, short.name) {
					pairs = append(pairs, [2]storedName{short, long})
				}
			}
			if temps[dir] && mayAlias(restoreTempName, short.name) {
				pairs = append(pairs, [2]storedName{short, {name: restoreTempName}})
			}
		}
	}
	return pairs
}

// hasAliasForm reports whether a name of rel, a slash path, has the 8.3
// alias form (aliasForm).
func hasAliasForm(rel string) bool {
	return slices.ContainsFunc(strings.Split(rel, "/"), func(name string) bool {
		_, _, _, ok := aliasForm(name)
		return ok
	})
}

// dirNames are the names in the directories of a restore's destination,
// inside root, as the restore finds them before it writes anything, each
// directory read once a restore (#2093 review, L2). Step 3 read a directory
// for each name it checked, so a directory of many names of the alias form,
// as a tree copied off a FAT volume holds, was read once for each of them.
type dirNames struct {
	root  *os.Root
	dirs  map[string]*dirListing // by the directory's path, inside root
	reads int                    // directories read, which a test counts
}

// dirListing is a directory's names, by their upper case as NTFS maps it
// (upcase), or the error that cut its reading short. infos, read only to name
// the file an alias opens, is each name's Lstat.
//
// #2235 (follow-up to item 2): they were upper-cased by strings.ToUpper,
// which maps ſ to S and ı to I, two names each on NTFS (#2192). So a name
// such as ſongfi~1.txt in a directory was taken for the file of the name
// SONGFI~1.TXT, and a restore's write of that name, which Windows opens as
// the short name of SongFileName.txt, wasn't refused here.
type dirListing struct {
	names map[string]string
	err   error
	infos map[string]os.FileInfo
}

func newDirNames(root *os.Root) *dirNames {
	return &dirNames{root: root, dirs: map[string]*dirListing{}}
}

// of is the listing of dir, a path inside the root, read the first time it
// is asked for.
func (d *dirNames) of(dir string) *dirListing {
	if l, ok := d.dirs[dir]; ok {
		return l
	}
	d.reads++
	l := &dirListing{names: map[string]string{}}
	f, err := d.root.Open(dir)
	if err == nil {
		var entries []os.DirEntry
		entries, err = f.ReadDir(-1)
		_ = f.Close()
		for _, e := range entries {
			l.names[upcase(e.Name())] = e.Name()
		}
	}
	l.err = err
	d.dirs[dir] = l
	return l
}

// opened is the name in dir, as listed, of the file or directory fi is, as
// os.SameFile tells (#2093 review, nit), or "".
func (d *dirNames) opened(dir string, l *dirListing, fi os.FileInfo) string {
	if l.infos == nil {
		l.infos = make(map[string]os.FileInfo, len(l.names))
		for _, name := range l.names {
			if info, err := d.root.Lstat(path.Join(dir, name)); err == nil {
				l.infos[name] = info
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(l.infos)) {
		if os.SameFile(fi, l.infos[name]) {
			return name
		}
	}
	return ""
}

// aliasedTarget is the refusal of a write of rel, inside the root, when a
// name of its path that has the 8.3 alias form opens another file or
// directory, one under another name in its directory: the alias the volume
// gave it (#2071). The write would replace that file, or, through a
// directory's alias, which prepareParents reuses as a directory there, go
// into that directory (#2093 review, L1). It covers what was at the
// destination before the restore, and an alias the names alone don't tell
// (mayAlias). A name of that form that opens something is looked for in its
// directory's names (of). One whose directory can't be read is refused, as
// what it opens can't be told (cantTellRefusal, #2119 review).
func (d *dirNames) aliasedTarget(rel string) error {
	names := strings.Split(rel, "/")
	for i, name := range names {
		if _, _, _, ok := aliasForm(name); !ok {
			continue
		}
		at := path.Join(names[:i+1]...)
		fi, err := d.root.Lstat(at)
		if err != nil {
			return nil // nothing is there, nor under it, to replace
		}
		dir := path.Dir(at)
		l := d.of(dir)
		isDir := i < len(names)-1
		if l.err != nil {
			return cantTellRefusal(rel, name, isDir, l.err)
		}
		if _, ok := l.names[upcase(name)]; ok {
			continue // the file or directory of that name, as any is
		}
		return aliasRefusal(rel, name, d.opened(dir, l, fi), isDir)
	}
	return nil
}

// cantTellRefusal is the refusal of a write of rel through name, one of its
// names in 8.3 form, when whether Windows opens it as another file's short
// name can't be told, for err: its directory can't be listed (aliasedTarget),
// or the name can't be looked up (aliasedAtWrite). isDir is whether name is
// a directory's, as for aliasRefusal (#2119 review, nit).
func cantTellRefusal(rel, name string, isDir bool, err error) error {
	if isDir {
		return fmt.Errorf("%w %s: can't tell whether Windows opens the directory name %q as the "+
			"8.3 short name of another directory: %w", errRefusingToRestore, rel, name, err)
	}
	return fmt.Errorf("%w %s: can't tell whether Windows opens %q as the 8.3 short name of "+
		"another file: %w", errRefusingToRestore, rel, name, err)
}

// aliasRefusal is the refusal of a write of rel through name, one of its
// names, which Windows opens as the 8.3 short name of opened, another name
// in its directory, or of a file or directory it can't name when opened is
// "". isDir is whether name is a directory's (aliasedTarget).
func aliasRefusal(rel, name, opened string, isDir bool) error {
	other := "another file"
	if isDir {
		other = "another directory"
	}
	if opened != "" {
		other = fmt.Sprintf("%q", opened)
	}
	if isDir {
		return fmt.Errorf("%w %s: Windows opens the directory name %q as the 8.3 short name of "+
			"%s in its directory, which the restore would write into; restore it to a new or empty directory, or "+
			"on Linux or macOS", errRefusingToRestore, rel, name, other)
	}
	return fmt.Errorf("%w %s: Windows opens that name as the 8.3 short name of %s in its "+
		"directory, which the restore would replace; restore it to a new or empty directory, or on Linux or "+
		"macOS", errRefusingToRestore, rel, other)
}

// aliasedWriteError is a refusal of one file found as it is written
// (aliasedAtWrite, #2105 item 4), or as it is published over a name taken
// since the restore checked the destination (takenRefusal, #2615): only that
// file fails, and the rest of its chunk is written.
type aliasedWriteError struct{ error }

// Unwrap returns the refusal.
func (e *aliasedWriteError) Unwrap() error { return e.error }

// writeRefusals are the files of a chunk that failed one by one, each with
// its own reason: refused as they were written (aliasedWriteError), or, on a
// walk of the chunk, a member that doesn't match the manifest (memberMismatch,
// #3165), or a file refused for its path or that the walk can't prove (the
// #3179 review, round 1). rest is what failed the chunk's other files that
// weren't restored, if anything, and left those files, when rest stopped a
// walk, so that its entry names some of them (#3165). noteGroupFailure
// counts each. walked is the key of the chunk a walk of which failed them,
// with files, the file each of refused is of, so that past a few of them the
// rest take one entry (the #3179 review, round 2, C); "" for a direct
// upload's object.
type writeRefusals struct {
	refused []error
	rest    error
	left    []*FileEntry
	walked  string
	files   []*FileEntry
}

// Error is each refusal, then rest if there is one, a line each.
func (w *writeRefusals) Error() string {
	return errors.Join(append(append([]error(nil), w.refused...), w.rest)...).Error()
}
