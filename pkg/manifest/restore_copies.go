package manifest

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// ErrTwoCopies is returned (wrapped) when a restore is refused because a
// version records one file under two spellings of its source root with
// different bytes, and no --keep-copy names the copy to restore (#1972).
// Nothing has been written, so the restore can be retried with one.
var ErrTwoCopies = errors.New("refusing to restore")

// ErrKeepCopy is returned (wrapped) when a --keep-copy (SetKeepCopies) names
// no copy of a file the restore holds under two spellings of its source root,
// or names two copies of one file (#1972). Nothing has been written.
var ErrKeepCopy = errors.New("refusing to restore")

// SetKeepCopies sets the copies a restore writes of files that one version
// records under two or more spellings of its Windows source root (#1972),
// as a v0.51.1 dataset prune compacted a chain whose root changed case.
// Each is a copy's recorded path, compared in slash form. Of such a file
// whose copies hold different bytes, nothing the version records says which
// is newer, so without one of them naming a copy the restore is refused with
// ErrTwoCopies, naming each copy. One that names no such copy of a file the
// restore holds, or a second copy of one file, refuses the restore with
// ErrKeepCopy. Returns the receiver for chaining.
func (se *SelectiveExtractor) SetKeepCopies(paths []string) *SelectiveExtractor {
	se.keepCopies = slices.Clone(paths)
	return se
}

// leftOutCopy is a copy of a file a restore doesn't write, because it writes
// another of the file's copies at its place (#1972): path is the copy's
// recorded path, and note says which copy is written instead, and why.
type leftOutCopy struct {
	path, note string
}

// copyPlace is an output path at which a restore holds one file under two or
// more spellings of its source root (#1972): rel, the path under the
// destination, and an entry for each spelling, in the order the restore's
// targets name them.
type copyPlace struct {
	rel     string
	entries []*FileEntry
}

// copiesOf reports whether a and b, two paths a restore writes at one output
// path, are one file under two spellings of its source root (#1972): each is
// under the root but for case, at one place (SourceRelative), and they
// aren't one spelling in slash form, which is a separator variant of one
// path (#1004) and keeps its old refusal. Two names under the root, which
// differ in case, or two places of one basename under --flatten, are two
// files.
func (se *SelectiveExtractor) copiesOf(a, b string) bool {
	if slashed(true, a) == slashed(true, b) {
		return false
	}
	rd := se.paths()
	ra, rb := rd.relative(a), rd.relative(b)
	return ra == rb && ra != slashed(rd.windowsFile(a), a) && rb != slashed(rd.windowsFile(b), b)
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
//   - Copies of different bytes are refused. Nothing the version records
//     orders them: the one under the root as recorded can be the older, and
//     a file's modification time is the source's, which a restore that keeps
//     old times sets back. The refusal names each copy with its size and
//     modification time, and how to choose one.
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
		why := "which --keep-copy names"
		for _, e := range at {
			if _, ok := keep[slashed(true, e.Path)]; !ok {
				continue
			}
			if kept != nil {
				return nil, fmt.Errorf("%w: --keep-copy names two copies of one file, %s and %s; name the one to restore",
					ErrKeepCopy, kept.Path, e.Path)
			}
			kept, keep[slashed(true, e.Path)] = e, true
		}
		if kept == nil {
			kept, why = se.recordedFirst(at), "which holds the same bytes"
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
			continue
		}
		for _, e := range pl.entries {
			switch {
			case e == kept:
				continue
			case e.chainDepth != top:
				left = append(left, leftOutCopy{e.Path, fmt.Sprintf("%s: left out for %s, a newer version's copy", e.Path, kept.Path)})
			case e.S3Key == "" && kept.S3Key != "":
				left = append(left, leftOutCopy{e.Path, fmt.Sprintf("%s: left out for %s, which is stored, as this copy never was", e.Path, kept.Path)})
			default:
				left = append(left, leftOutCopy{e.Path, fmt.Sprintf("%s: left out for %s, %s", e.Path, kept.Path, why)})
			}
		}
	}
	for _, p := range se.keepCopies {
		if !keep[slashed(true, p)] {
			return nil, fmt.Errorf("%w: --keep-copy %s names no copy of a file that one version records under two spellings "+
				"of its source root, among the files of this restore", ErrKeepCopy, p)
		}
	}
	if n == 0 {
		return left, nil
	}
	return nil, fmt.Errorf("%w: %d file(s) that one version records under two spellings of its source root, with different "+
		"bytes, and nothing it records says which copy is newer (a v0.51.1 dataset prune of a chain whose root changed "+
		"case writes such a version): %s. Re-run with --keep-copy PATH, the recorded path of the copy to restore, once for "+
		"each file, or restore each copy by its recorded path (--file PATH) into a destination of its own",
		ErrTwoCopies, n, strings.Join(refused, "; "))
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
// with its size and modification time: "rel: A (4 bytes, modified …) or B
// (5 bytes, modified …)".
func describeCopies(rel string, copies []*FileEntry) string {
	names := make([]string, len(copies))
	for i, e := range copies {
		mod := "no modification time recorded"
		if !e.ModTime.IsZero() {
			mod = "modified " + e.ModTime.UTC().Format(time.RFC3339)
		}
		names[i] = fmt.Sprintf("%s (%d bytes, %s)", e.Path, e.Size, mod)
	}
	return rel + ": " + strings.Join(names, " or ")
}
