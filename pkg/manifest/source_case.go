package manifest

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// probeNamesMax bounds how many names of a source directory
// ProbeSourceFoldsCase reads looking for one to look up under another
// case.
const probeNamesMax = 256

// ProbeSourceFoldsCase reports whether the filesystem holding dir, a
// source directory, opens a name under another case as the same file
// (Manifest.SourceFoldsCase, #2297). It reads up to probeNamesMax names of
// dir, and looks up the first that holds an ASCII letter with each such
// letter's case swapped: the same file there means the filesystem ignores
// case, none or another file that it keeps it. It writes nothing, as a
// source may be read-only, and reads nothing beyond dir's names. It
// returns nil when it can't tell: dir can't be read, or no name of it
// holds an ASCII letter. A filesystem that compares case per directory, as
// Linux's casefold attribute and Windows' per-directory case sensitivity
// let one do, is answered for dir.
func ProbeSourceFoldsCase(dir string) *bool {
	d, err := os.Open(dir)
	if err != nil {
		return nil
	}
	defer func() { _ = d.Close() }()
	for read := 0; read < probeNamesMax; {
		names, err := d.Readdirnames(min(64, probeNamesMax-read))
		read += len(names)
		for _, name := range names {
			if folds, ok := foldsCaseAt(dir, name); ok {
				return &folds
			}
		}
		if err != nil || len(names) == 0 {
			return nil // io.EOF: no name tells
		}
	}
	return nil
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
