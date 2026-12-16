package manifest

import (
	"errors"
	"hash/maphash"
	"io/fs"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/scttfrdmn/cargoship/internal/sourcefs"
)

// probeNamesMax bounds how many names of a source ProbeSourceFoldsCase
// reads looking for one to look up under another case, and probeDirsMax
// how many of its directories it reads them in.
const (
	probeNamesMax = 256
	probeDirsMax  = 16
)

// ProbeSourceFoldsCase reports whether the filesystem holding dir, a
// source directory, opens a name under another case as the same file
// (Manifest.SourceFoldsCase, #2297). It looks up the first name that holds
// an ASCII letter with each such letter's case swapped: the same file
// there means the filesystem ignores case, none or another file that it
// keeps it. It reads dir's names first and then, when none holds a letter,
// as of a root that holds only 2024/ and 2025/, those of the directories
// among them, breadth first (#2297 review), up to probeNamesMax names in
// probeDirsMax directories, following no link. It writes nothing, as a
// source may be read-only. It returns nil when it can't tell: dir can't be
// read, or no name it read holds an ASCII letter.
//
// A filesystem can compare case per directory: Linux's casefold attribute,
// Windows' per-directory case sensitivity, a Samba share of a filesystem
// that keeps case, a volume mounted below. The answer is the directory's
// that told, and the scan of the source records that it keeps case when it
// finds a directory that holds two names equal but for case (CasePairs).
func ProbeSourceFoldsCase(dir string) *bool {
	return probeTree(sourcefs.OpenDir(dir))
}

// ProbeSourceFoldsCaseAt is ProbeSourceFoldsCase of the directory root holds
// open (#2273 review): each name is listed, and looked up, through a handle
// opened relative to the root's, following no link, so a directory on the
// root's path, or the root itself, swapped for a link since the root was
// opened changes nothing it reads. A ghostship cycle reads its watch path
// through one handle, and the answer, recorded in the version, is what a
// merge of the chain and verify fold names by. It returns nil for a root
// that isn't a directory held open.
func ProbeSourceFoldsCaseAt(root *sourcefs.Root) *bool {
	return probeTree(root.OpenDir())
}

// probeTree is the probe of the tree below d, which it closes, read
// breadth first through handles opened relative to d's; nil when err, the
// error opening d, is set.
func probeTree(d *sourcefs.Dir, err error) *bool {
	if err != nil {
		return nil
	}
	queue, read := []*sourcefs.Dir{d}, 0
	defer func() {
		for _, d := range queue {
			_ = d.Close()
		}
	}()
	for i := 0; i < len(queue) && i < probeDirsMax && read < probeNamesMax; i++ {
		folds, n, subs := probeDir(queue[i], probeNamesMax-read, probeDirsMax-len(queue))
		if folds != nil {
			return folds
		}
		read += n
		queue = append(queue, subs...)
	}
	return nil
}

// probeDir looks up, under another case, the first of up to most names of
// d that tells whether its filesystem ignores case (foldsCaseAt). It
// returns the answer, nil when none told, the number of names it read, and
// up to dirs of the directories among them, which are no links, opened in
// d for the caller to close.
func probeDir(d *sourcefs.Dir, most, dirs int) (*bool, int, []*sourcefs.Dir) {
	var subs []*sourcefs.Dir
	read := 0
	for read < most {
		names, err := d.Readdirnames(min(64, most-read))
		read += len(names)
		for _, name := range names {
			if folds, ok := foldsCaseAt(d, name); ok {
				for _, sub := range subs {
					_ = sub.Close()
				}
				return &folds, read, nil
			}
			if len(subs) < dirs {
				if sub := openSubdir(d, name); sub != nil {
					subs = append(subs, sub)
				}
			}
		}
		if err != nil || len(names) == 0 {
			break // io.EOF: no more names
		}
	}
	return nil, read, subs
}

// openSubdir opens name in d when it is a directory, and no link; nil
// otherwise, or when it can't be opened.
func openSubdir(d *sourcefs.Dir, name string) *sourcefs.Dir {
	if fi, err := d.Lstat(name); err != nil || !fi.IsDir() {
		return nil
	}
	sub, err := d.OpenDir(name)
	if err != nil {
		return nil
	}
	return sub
}

// CasePairs finds, as a walk of a source lists it, a directory that holds
// two names that a source that ignores case could take for one: names equal
// as verify folds them (foldedKey, foldsFully: Unicode case folding and
// normalization, as APFS folds them). Such a directory keeps them apart,
// whatever the probe of the root found (ProbeSourceFoldsCase), and a
// version whose scan finds one records that its source keeps case. The zero
// value is ready to use.
//
// Two names equal but for the case of their ASCII letters are what a merge
// that folded the names of a version would take for a type change (#2297
// review): the file dir beside the directory Dir/, both in the source, had
// a version that stored dir hide Dir/x, and the version after it store
// Dir/x and hide dir, for as long as both stay. Any other two are what
// verify of a version that records its source ignores case would take for
// a pair that a restore loses (round 2): an NTFS source keeps straße apart
// from strasse, and an NFD name from its NFC form, and verify failed such
// a version, as did each one `sync --force` wrote. The version records that
// its source keeps case, the merge's safe side, so verify compares its
// names exactly.
//
// It holds, for each directory on the walk's current path, a hash of each
// name seen in it so far, folded. Two names that hash alike count as a
// pair, which records that the source keeps case: the safe answer. Every
// name is hashed: one of ASCII characters other than letters can fold
// alike with another, as ; does with the Greek question mark (U+037E).
type CasePairs struct {
	seed   maphash.Seed
	seeded bool
	trail  []caseDir
	found  string
}

// caseDir is a directory on the walk's path, and the hashes of its names.
type caseDir struct {
	path  string
	names map[uint64]struct{}
}

// See records path, which a walk visits after the directory above it and
// before any path beside it in that directory that sorts after it and what
// it holds (filepath.Walk and WalkDir), and whether it is a directory. It
// reports whether path is the second of the first pair (Found).
func (c *CasePairs) See(path string, dir bool) bool {
	if c.found != "" {
		return false
	}
	if !c.seeded {
		c.seed, c.seeded = maphash.MakeSeed(), true
	}
	path = filepath.Clean(path)
	parent := filepath.Dir(path)
	for n := len(c.trail); n > 0 && c.trail[n-1].path != parent; n = len(c.trail) {
		c.trail[n-1] = caseDir{} // round 2: its names go, not only its place on the trail
		c.trail = c.trail[:n-1]
	}
	if n := len(c.trail); n > 0 {
		h := maphash.String(c.seed, pairKey(filepath.Base(path)))
		top := &c.trail[n-1]
		if _, seen := top.names[h]; seen {
			c.found, c.trail = path, nil
			return true
		}
		if top.names == nil {
			top.names = make(map[uint64]struct{})
		}
		top.names[h] = struct{}{}
	}
	if dir {
		c.trail = append(c.trail, caseDir{path: path})
	}
	return false
}

// Found returns the path See found the second name of a pair at, or "".
func (c *CasePairs) Found() string { return c.found }

// pairKey is name folded as verify folds it (foldedKey, foldsFully), which
// takes a name of ASCII characters alone to its upper case: so such a name
// is upper-cased, and only any other is folded (#2297 review round 3). The
// fold costs a name about 400 ns and 3 allocations, on the walk's goroutine,
// at each name of a source that ignores case.
func pairKey(name string) string {
	for i := 0; i < len(name); i++ {
		if name[i] >= utf8.RuneSelf {
			return foldedKey(name, foldsFully, true)
		}
	}
	return strings.ToUpper(name)
}

// foldsCaseAt reports whether name, a name in d, is opened under its
// ASCII letters' other case as the same file, and ok whether that tells:
// name holds such a letter, and both lookups answered.
func foldsCaseAt(d *sourcefs.Dir, name string) (folds, ok bool) {
	other := swapASCIICase(name)
	if other == name {
		return false, false
	}
	fi, err := d.Lstat(name)
	if err != nil {
		return false, false // gone since it was listed
	}
	oi, err := d.Lstat(other)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, true
	case err != nil:
		return false, false
	}
	return sourcefs.SameFile(fi, oi), true
}

// swapASCIICase is s with each ASCII letter's case swapped.
func swapASCIICase(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case 'a' <= r && r <= 'z':
			return r - 'a' + 'A'
		case 'A' <= r && r <= 'Z':
			return r - 'A' + 'a'
		}
		return r
	}, s)
}

// foldsCase reports whether m records that its source ignores case
// (SourceFoldsCase).
func foldsCase(m *Manifest) bool {
	return m.SourceFoldsCase != nil && *m.SourceFoldsCase
}

// recordsKeepingCase reports whether m records that its source keeps case:
// false, not nothing, which each version before v0.54.0 records.
func recordsKeepingCase(m *Manifest) bool {
	return m.SourceFoldsCase != nil && !*m.SourceFoldsCase
}

// foldASCII is k with its ASCII letters lower-cased: a place of a version
// whose source ignores case, as typed places compare it (placeKey, #2297).
// Only ASCII letters are folded. Every filesystem that ignores case folds
// them alike, while beyond ASCII they don't: APFS folds ß to ss, which NTFS
// and HFS+ keep apart, and NTFS keeps ſ apart from s. A merge that folded a
// name more than its source did would hide a file the source still holds,
// so beyond ASCII a name keeps its case, and a type change between two such
// spellings is refused by a restore that folds them, as before.
func foldASCII(k string) string {
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r - 'A' + 'a'
		}
		return r
	}, k)
}
