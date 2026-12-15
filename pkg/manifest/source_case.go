package manifest

import (
	"errors"
	"hash/maphash"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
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
	queue, read := []string{dir}, 0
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
// dir that tells whether its filesystem ignores case (foldsCaseAt). It
// returns the answer, nil when none told, the number of names it read, and
// up to dirs of the directories among them, which are no links.
func probeDir(dir string, most, dirs int) (*bool, int, []string) {
	d, err := os.Open(dir)
	if err != nil {
		return nil, 0, nil
	}
	defer func() { _ = d.Close() }()
	var subs []string
	read := 0
	for read < most {
		es, err := d.ReadDir(min(64, most-read))
		read += len(es)
		for _, e := range es {
			if folds, ok := foldsCaseAt(dir, e.Name()); ok {
				return &folds, read, nil
			}
			if e.IsDir() && len(subs) < dirs {
				subs = append(subs, filepath.Join(dir, e.Name()))
			}
		}
		if err != nil || len(es) == 0 {
			break // io.EOF: no more names
		}
	}
	return nil, read, subs
}

// CasePairs finds, as a walk of a source lists it, a directory that holds
// two names equal but for the case of their ASCII letters (#2297 review).
// Such a directory keeps case, whatever the probe of the root found
// (ProbeSourceFoldsCase), and it is what a merge that folded the names of
// a version of it would take for a type change: the file dir beside the
// directory Dir/, both in the source, had a version that stored dir hide
// Dir/x, and the version after it store Dir/x and hide dir, for as long as
// both stay. A version whose scan finds one records that its source keeps
// case. The zero value is ready to use.
//
// It holds, for each directory on the walk's current path, a hash of each
// name in it seen so far that holds an ASCII letter, folded (foldASCII).
// Two names that hash alike count as a pair, which records that the source
// keeps case: the safe answer.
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
		c.trail = c.trail[:n-1]
	}
	if n := len(c.trail); n > 0 {
		if h, ok := c.foldedHash(filepath.Base(path)); ok {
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
	}
	if dir {
		c.trail = append(c.trail, caseDir{path: path})
	}
	return false
}

// Found returns the path See found the second name of a pair at, or "".
func (c *CasePairs) Found() string { return c.found }

// foldedHash is the hash of name with its ASCII letters lower-cased
// (foldASCII), and whether name holds one: one that doesn't is equal but
// for case to no other name.
func (c *CasePairs) foldedHash(name string) (uint64, bool) {
	if !strings.ContainsFunc(name, func(r rune) bool { return 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' }) {
		return 0, false
	}
	return maphash.String(c.seed, foldASCII(name)), true
}

// foldsCaseAt reports whether name, a name in dir, is opened under its
// ASCII letters' other case as the same file, and ok whether that tells:
// name holds such a letter, and both lookups answered.
func foldsCaseAt(dir, name string) (folds, ok bool) {
	other := swapASCIICase(name)
	if other == name {
		return false, false
	}
	fi, err := os.Lstat(filepath.Join(dir, name))
	if err != nil {
		return false, false // gone since it was listed
	}
	oi, err := os.Lstat(filepath.Join(dir, other))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, true
	case err != nil:
		return false, false
	}
	return os.SameFile(fi, oi), true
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
