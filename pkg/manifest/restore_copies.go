package manifest

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
)

// ErrTwoCopies is returned (wrapped) when a restore is refused because a
// version records one file under two spellings of its source root, not
// recorded as the same bytes, and no --keep-copy names the copy to restore
// (#1972). Nothing has been written, so the restore can be retried with one.
var ErrTwoCopies = errors.New("refusing to restore")

// ErrKeepCopy is returned (wrapped) when a --keep-copy (SetKeepCopies) names
// no copy of a file the restore holds under two spellings of its source root,
// or names two copies of one file (#1972). Nothing has been written.
var ErrKeepCopy = errors.New("refusing to restore")

// SetKeepCopies sets the copies a restore writes of files that one version
// records under two or more spellings of its Windows source root (#1972),
// as a v0.51.1 dataset prune compacted a chain whose root changed case.
// Each is a copy's recorded path, compared in slash form. Of such a file
// whose copies aren't recorded as the same bytes, nothing the version
// records says which is newer, so without one of them naming a copy the
// restore is refused with ErrTwoCopies, naming each copy; of copies of one
// file's bytes, it chooses the copy read. One that names no such copy of a
// file the restore holds, or a second copy of one file, refuses the restore
// with ErrKeepCopy. CheckKeepCopies decides them before the restore.
// Returns the receiver for chaining.
func (se *SelectiveExtractor) SetKeepCopies(paths []string) *SelectiveExtractor {
	se.keepCopies = slices.Clone(paths)
	return se
}

// leftOutCopy is a copy of a file a restore doesn't write, because it writes
// another of the file's copies at its place (#1972): path is the copy's
// recorded path, note says which copy is written instead, and why, and why
// is the reason alone, one of the why* phrases.
type leftOutCopy struct {
	path, note, why string
}

// Why decideCopies writes the copy it writes of a file (leftOutCopy.why).
const (
	whyNamed  = "which --keep-copy names"
	whySame   = "which holds the same bytes"
	whyNewer  = "a newer version's copy"
	whyStored = "which is stored, as this copy never was"
)

// copyPlace is an output path at which a restore holds one file under two or
// more spellings of its source root (#1972): rel, the path under the
// destination, and an entry for each spelling, in the order the restore's
// targets name them.
type copyPlace struct {
	rel     string
	entries []*FileEntry
}

// fileAt is one file of a restore at one path under its destination: out is
// the path, and file is what the entries of the file share there (fileOf).
type fileAt struct {
	out, file string
}

// fileOf returns what the entries of one file share, of the file recorded as
// p (#1972). For a file under the source root but for case, that is its
// place under the root (SourceRelative), which each copy of it under a
// spelling of the root shares. For any other file, it is p. So two names
// under the root that differ in case, or two places of one basename under
// --flatten, are two files.
//
// The copies of a file are its entries in more than one slash form. Two
// entries in one slash form are one copy: the parts of a split file, or two
// separator variants of one path (#1004), which keep their old refusal as
// two files.
func (se *SelectiveExtractor) fileOf(p string) string {
	rd := se.paths()
	if r := rd.relative(p); r != slashed(rd.windowsFile(p), p) {
		return "\x00" + r // under the root; no recorded path holds a NUL
	}
	return p
}

// sameSlashForm returns a test of whether an entry's path is p in slash form.
func sameSlashForm(p string) func(*FileEntry) bool {
	s := slashed(true, p)
	return func(e *FileEntry) bool { return slashed(true, e.Path) == s }
}

// decideCopies decides each of places, one file a restore holds under two or
// more spellings of its source root (#1972), as MergeChain decides one place
// (#1982), so a restore, the merged view and the sync delta agree:
//   - Across versions, the newer version's copy is the file (placedFirst).
//   - Of one version's, an unstored copy decides nothing (#902).
//   - Of one version's stored copies, the one --keep-copy names is written.
//   - Without one, copies of the same bytes (samePartsBytes) are one file,
//     and the one under the root as recorded is written, or else the first
//     in slash form.
//   - Copies not recorded as the same bytes are refused. Nothing the
//     version records orders them: the one under the root as recorded can
//     be the older, and a file's modification time is the source's, which a
//     restore that keeps old times sets back. The refusal names each copy
//     with its size and modification time, and how to choose one.
//
// It returns the copies the restore leaves out, and the refusal, wrapping
// ErrTwoCopies, or one wrapping ErrKeepCopy for a --keep-copy that names
// no copy of a file in places, or two copies of one.
func (se *SelectiveExtractor) decideCopies(places []*copyPlace) ([]leftOutCopy, error) {
	keep := make(map[string]bool, len(se.keepCopies)) // the --keep-copy paths, in slash form
	for _, p := range se.keepCopies {
		keep[slashed(true, p)] = false
	}
	parts := se.partsOf(places)
	var left []leftOutCopy
	var refused []string
	var example string // a --keep-copy of the first file refused, for the refusal
	n := 0
	for _, pl := range places {
		top := pl.entries[0].chainDepth
		for _, e := range pl.entries {
			top = min(top, e.chainDepth)
		}
		var at []*FileEntry // the newest version's copies, stored when any is (#902)
		for _, e := range pl.entries {
			if e.chainDepth == top && e.S3Key != "" {
				at = append(at, e)
			}
		}
		if len(at) == 0 {
			for _, e := range pl.entries {
				if e.chainDepth == top {
					at = append(at, e)
				}
			}
		}
		var kept *FileEntry
		why := whyNamed
		for _, e := range at {
			if _, ok := keep[slashed(true, e.Path)]; !ok {
				continue
			}
			if kept != nil {
				return nil, fmt.Errorf("%w: --keep-copy names two copies of one file, %q and %q; name the one to restore",
					ErrKeepCopy, kept.Path, e.Path)
			}
			kept, keep[slashed(true, e.Path)] = e, true
		}
		if kept == nil {
			kept, why = se.recordedFirst(at), whySame
			for _, e := range at {
				if e != kept && !samePartsBytes(parts[pathAt{e.Path, e.chainDepth}], parts[pathAt{kept.Path, kept.chainDepth}]) {
					kept = nil
					break
				}
			}
		}
		if kept == nil {
			n++
			if len(refused) < maxListedCollisions {
				refused = append(refused, describeCopies(pl.rel, at))
			}
			if example == "" {
				example = keepCopyExample(at[0].Path)
			}
			continue
		}
		for _, e := range pl.entries {
			w := why
			switch {
			case e == kept:
				continue
			case e.chainDepth != top:
				w = whyNewer
			case e.S3Key == "" && kept.S3Key != "":
				w = whyStored
			}
			left = append(left, leftOutCopy{e.Path, fmt.Sprintf("%s: left out for %s, %s", e.Path, kept.Path, w), w})
		}
	}
	for _, p := range se.keepCopies {
		if !keep[slashed(true, p)] {
			return nil, fmt.Errorf("%w: --keep-copy %q names no copy of a file that one version records under two spellings "+
				"of its source root, among the files of this restore", ErrKeepCopy, p)
		}
	}
	if n == 0 {
		return left, nil
	}
	return nil, fmt.Errorf("%w: %d file(s) that one version records under two spellings of its source root, not recorded "+
		"as the same bytes, and nothing it records says which copy is newer (a v0.51.1 dataset prune of a chain whose root "+
		"changed case writes such a version): %s. Re-run with --keep-copy PATH, the recorded path of the copy to restore, "+
		"once for each file, %s, or restore each "+
		"copy by its recorded path (--file PATH) into a destination of its own",
		ErrTwoCopies, n, strings.Join(refused, "; "), example)
}

// CheckKeepCopies decides, before a restore of targets requests or writes
// anything, what it does with the files it holds under two or more spellings
// of their Windows source root (#1972), as BatchRestore decides them. It
// returns the notes of the copies the restore leaves out (RestoreStats.Copies,
// uncapped), or the error BatchRestore refuses with: one wrapping ErrKeepCopy
// for a --keep-copy (SetKeepCopies) that names no copy of such a file, or two
// copies of one, or one wrapping ErrTwoCopies for copies not recorded as the
// same bytes that no --keep-copy chooses between. A restore checks it before
// it requests a Glacier retrieval, which is paid, or saves a job, and a dry
// run reports it (#2017 review round 2). Targets are resolved as
// BatchRestore resolves them; one that doesn't resolve fails on its own.
//
// Copies are found by the path under the destination alone, which a file's
// copies share on every destination. Two files that a destination's
// filesystem makes one path, which BatchRestore refuses, aren't looked for.
func (se *SelectiveExtractor) CheckKeepCopies(targets []string) ([]string, error) {
	entries := make([]*FileEntry, 0, len(targets))
	for _, target := range targets {
		if e, _, err := se.resolveTarget(target); err == nil && e != nil {
			entries = append(entries, e)
		}
	}
	left, err := se.decideCopies(se.placesOfCopies(entries))
	if err != nil {
		return nil, err
	}
	notes := make([]string, len(left))
	for i, c := range left {
		notes[i] = c.note
	}
	return notes, nil
}

// placesOfCopies returns the places at which a restore of entries holds one
// file under two or more spellings of its source root (#1972): a file's
// entries (fileOf) at one path under the destination, in more than one slash
// form, each copy listed once, in the order entries first names it. A
// file's copies are at one path whatever the destination folds, so the path
// is the one under the destination as the source records it, and
// checkOutputCollisions decides these places too.
//
// #2017 review round 3: each entry was compared only with the first to claim
// its path. So a copy compared with another file there wasn't found to be a
// copy: b/x.txt recorded before a/x.txt's copies under --flatten, or, in
// checkOutputCollisions on a destination that ignores case, X.txt before
// x.txt's. A --keep-copy of the copy was then refused as naming none. An
// entry is now found with its file, whatever came first.
func (se *SelectiveExtractor) placesOfCopies(entries []*FileEntry) []*copyPlace {
	var placeOf map[fileAt]*copyPlace
	var places []*copyPlace
	for _, e := range entries {
		if e == nil {
			continue
		}
		segs, err := se.restoreSegments(e.Path)
		if err != nil {
			continue // fails on its own, with its own reason
		}
		k := fileAt{filepath.Join(segs...), se.fileOf(e.Path)}
		pl := placeOf[k]
		switch {
		case pl == nil:
			if placeOf == nil {
				placeOf = make(map[fileAt]*copyPlace, len(entries))
			}
			placeOf[k] = &copyPlace{rel: k.out, entries: []*FileEntry{e}}
		case !slices.ContainsFunc(pl.entries, sameSlashForm(e.Path)):
			pl.entries = append(pl.entries, e) // a copy under another spelling of the root
			if len(pl.entries) == 2 {
				places = append(places, pl)
			}
		}
	}
	return places
}

// SpelledCopies is a file that a version records under two or more
// spellings of its Windows source root (#1972), and what a restore does
// with it, as CopiesUnderRootSpellings returns it for list and verify (#2017
// review round 2).
type SpelledCopies struct {
	// Path is where a restore writes the file under its destination, in
	// slash form.
	Path string
	// Copies is the path each copy records.
	Copies []string
	// Written is the copy a restore writes, leaving the others out; "" when
	// the restore is refused unless --keep-copy names one, the copies not
	// recorded as the same bytes.
	Written string

	note string
}

// Note says what a restore does with c, naming each copy with its size and
// modification time: `x.txt: "C:\\Data\\x.txt" (4 bytes, modified …) or
// "c:\\data\\x.txt" (5 bytes, modified …), not recorded as the same bytes:
// a restore refuses it until --keep-copy names one, such as --keep-copy
// C:/Data/x.txt (in slash form, which every shell passes as it is)`
// (keepCopyExample), or, of copies of one file's bytes, `…, the same bytes,
// so a restore writes "C:\\Data\\x.txt"`.
func (c SpelledCopies) Note() string { return c.note }

// CopiesUnderRootSpellings returns each file m records under two or more
// spellings of its Windows source root, as a v0.51.1 dataset prune of a
// chain whose root changed case writes a version (#1972), with what a
// restore of m's files does with it, so list and verify say so before a
// restore is refused (#2017 review round 2). m is a version's manifest or
// its chain's merged view (MergeChain). It returns nil when m records no
// such file.
func CopiesUnderRootSpellings(m *Manifest) []SpelledCopies {
	se := &SelectiveExtractor{manifest: m}
	entries := make([]*FileEntry, len(m.Files))
	for i := range m.Files {
		entries[i] = &m.Files[i]
	}
	var out []SpelledCopies
	for _, pl := range se.placesOfCopies(entries) {
		c := SpelledCopies{Path: filepath.ToSlash(pl.rel)}
		for _, e := range pl.entries {
			c.Copies = append(c.Copies, e.Path)
		}
		desc := describeCopies(c.Path, pl.entries)
		left, err := se.decideCopies([]*copyPlace{pl})
		if err != nil {
			c.note = fmt.Sprintf("%s, not recorded as the same bytes: a restore refuses it until --keep-copy names one, %s",
				desc, keepCopyExample(pl.entries[0].Path))
			out = append(out, c)
			continue
		}
		for _, e := range pl.entries {
			if !slices.ContainsFunc(left, func(l leftOutCopy) bool { return l.path == e.Path }) {
				c.Written = e.Path
				break
			}
		}
		switch why := left[0].why; why {
		case whySame:
			c.note = fmt.Sprintf("%s, the same bytes, so a restore writes %q", desc, c.Written)
		case whyStored:
			c.note = fmt.Sprintf("%s: a restore writes %q, the only copy stored", desc, c.Written)
		default:
			c.note = fmt.Sprintf("%s: a restore writes %q, %s", desc, c.Written, why)
		}
		out = append(out, c)
	}
	return out
}

// readInDoubleQuotes is the characters some shell reads even within double
// quotes: sh, bash and zsh read $, `, \, " and ! (history); PowerShell reads
// $, ` and ", and takes the curly quotes ‘ ’ “ ” „ for quotes too (#2017
// review round 4); cmd reads % and !.
const readInDoubleQuotes = "$`\\\"!%‘’“”„"

// keepCopyExample offers the --keep-copy that names the copy recorded as p,
// as a refusal and list's note offer it: "such as --keep-copy ARG (…)". ARG
// is p in slash form, which a shell passes as it is, where a POSIX shell
// reads a `\` as an escape. A path with a space, or another character a
// shell splits, globs or runs on, is double-quoted, which sh, bash, zsh,
// PowerShell and cmd all pass as it is. A path with a character that some
// shell reads even within double quotes (readInDoubleQuotes), such as the $
// of $RECYCLE.BIN, is offered as it is, with a word to quote it for the
// shell, since no one quoting passes it through every shell. #2017 review
// round 3: strconv.Quote's double quotes, which round 2 offered, let sh
// expand a $ or a `.
func keepCopyExample(p string) string {
	s := slashed(true, p)
	if read := readByShells(s); read != "" {
		return "such as --keep-copy " + s + " (in slash form; quote it for your shell, since shells read its " + read +
			" differently)"
	}
	const asIs = " (in slash form, which every shell passes as it is)"
	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("/._-:+@=", r) {
			return `such as --keep-copy "` + s + `"` + asIs
		}
	}
	return "such as --keep-copy " + s + asIs
}

// readByShells names the characters of s that some shell reads even within
// double quotes (readInDoubleQuotes), each once, in the order s holds them:
// "$", "$ and !", or "$, ` and !"; or "" when s holds none.
func readByShells(s string) string {
	var read []string
	for _, r := range s {
		if c := string(r); strings.ContainsRune(readInDoubleQuotes, r) && !slices.Contains(read, c) {
			read = append(read, c)
		}
	}
	if len(read) < 2 {
		return strings.Join(read, "")
	}
	return strings.Join(read[:len(read)-1], ", ") + " and " + read[len(read)-1]
}

// pathAt is a path of one version of a merged view, by its chain depth.
type pathAt struct {
	path  string
	depth int
}

// partsOf returns the entries of each copy in places, part by part, so a
// split file's copies are compared whole (samePartsBytes).
func (se *SelectiveExtractor) partsOf(places []*copyPlace) map[pathAt][]FileEntry {
	if len(places) == 0 {
		return nil
	}
	parts := make(map[pathAt][]FileEntry)
	for _, pl := range places {
		for _, e := range pl.entries {
			parts[pathAt{e.Path, e.chainDepth}] = nil
		}
	}
	for _, f := range se.manifest.Files {
		k := pathAt{f.Path, f.chainDepth}
		if ps, ok := parts[k]; ok {
			parts[k] = append(ps, f)
		}
	}
	return parts
}

// recordedFirst returns, of copies, the first in slash form under the
// manifest's root as it spells it, or else the first in slash form, as
// spellingsKept keeps one of a version's spellings of one file's bytes.
func (se *SelectiveExtractor) recordedFirst(copies []*FileEntry) *FileEntry {
	root := strings.TrimSuffix(slashed(true, se.manifest.SourcePath), "/") + "/"
	var first, under *FileEntry
	for _, e := range copies {
		s := slashed(true, e.Path)
		if first == nil || s < slashed(true, first.Path) {
			first = e
		}
		if strings.HasPrefix(s, root) && (under == nil || s < slashed(true, under.Path)) {
			under = e
		}
	}
	if under != nil {
		return under
	}
	return first
}

// describeCopies names the copies at rel for ErrTwoCopies's refusal, each
// quoted, with its size and modification time: `rel: "A" (4 bytes, modified
// …) or "B" (5 bytes, modified …)`.
func describeCopies(rel string, copies []*FileEntry) string {
	names := make([]string, len(copies))
	for i, e := range copies {
		mod := "no modification time recorded"
		if !e.ModTime.IsZero() {
			mod = "modified " + e.ModTime.UTC().Format(time.RFC3339)
		}
		names[i] = fmt.Sprintf("%q (%d bytes, %s)", e.Path, e.Size, mod)
	}
	return rel + ": " + strings.Join(names, " or ")
}
