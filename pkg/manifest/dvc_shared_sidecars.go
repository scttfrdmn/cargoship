package manifest

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/text/unicode/norm"
)

// dvcSidecar is where an export writes one file's .dvc file (#2413).
type dvcSidecar struct {
	entry string // the entry's recorded path
	rel   string // the .dvc file's slash-separated path under the output directory
	out   string // the same path, joined onto the output directory
	depth int    // the entry's chainDepth: 0 for the newest version's
}

// refuseSharedSidecars refuses an export of m into outputDir, which root
// holds, when two of its files' .dvc files are one file there (#2413). On an
// output directory that ignores case, Data.csv.dvc and data.csv.dvc are one
// file. The export wrote Data.csv's, then found it at data.csv.dvc and kept
// it as an existing .dvc file, so data.csv had none, and the export counted
// it kept and exited 0. With --force, data.csv's replaced Data.csv's.
//
// The .dvc paths are compared as a restore compares its output paths, and
// for the same reasons (outputCollisions, #2192): as the output directory
// folds case and Unicode normalization, which it is probed for as a restore
// probes its destination (caseInsensitive, normalizationInsensitive), and as
// Windows opens a name (rootName). The probes, which write a file there, run
// only when two .dvc paths could be one file on some file system. It runs
// before anything is written. An entry whose path dvcRelPath refuses is left
// to fail on its own, in order. Two entries with one relative path are left
// as they were: that is no difference of case or normalization.
func (m *Manifest) refuseSharedSidecars(root *os.Root, outputDir string, opts *DVCGenerateOptions) error {
	var sidecars []dvcSidecar
	rd := readingOf(m.SourcePath, m.Files)
	seen := make(map[string]bool, len(m.Files))
	for _, e := range m.Files {
		if e.ContentHash == "" || seen[e.Path] {
			continue
		}
		seen[e.Path] = true
		rel, err := dvcRelPath(rd, e.Path)
		if err != nil {
			continue
		}
		rel += ".dvc"
		sidecars = append(sidecars, dvcSidecar{entry: e.Path, rel: rel,
			out: filepath.Join(outputDir, filepath.FromSlash(rel)), depth: e.chainDepth})
	}
	key := func(s dvcSidecar, c caseFolding, foldNorm bool) string {
		return foldedKey(rootName(outputDir, s.out), c, foldNorm)
	}
	// shares reports whether two of the .dvc paths are one file on an output
	// directory that folds case as c, and Unicode normalization when foldNorm.
	shares := func(c caseFolding, foldNorm bool) bool {
		rels := make(map[string]string, len(sidecars))
		for _, s := range sidecars {
			k := key(s, c, foldNorm)
			if r, ok := rels[k]; ok && r != s.rel {
				return true
			}
			rels[k] = s.rel
		}
		return false
	}
	// APFS's folding (foldsFully) and NTFS's (upcases) each make some pairs
	// one name that the other keeps apart.
	if !shares(foldsFully, true) && !shares(upcases, false) {
		return nil
	}

	warn := opts.warnings()
	probeCase := func(root *os.Root) (bool, error) { return caseInsensitive(root, warn) }
	probeNorm := func(root *os.Root) (bool, error) { return normalizationInsensitive(root, warn) }
	if opts.caseProbe != nil {
		probeCase = opts.caseProbe
	}
	if opts.normProbe != nil {
		probeNorm = opts.normProbe
	}
	fold, foldErr := probeCase(root)
	foldNorm, normErr := probeNorm(root)
	folding := destFolding(fold, foldNorm)

	owner := make(map[string]dvcSidecar, len(sidecars))
	var pairs [][2]dvcSidecar
	for _, s := range sidecars {
		k := key(s, folding, foldNorm)
		prev, ok := owner[k]
		if !ok {
			owner[k] = s
			continue
		}
		if prev.rel != s.rel {
			pairs = append(pairs, [2]dvcSidecar{prev, s})
		}
	}
	if len(pairs) == 0 {
		return nil
	}
	return sharedSidecarsError(outputDir, pairs, fold, foldNorm, fold && foldErr != nil, foldNorm && normErr != nil)
}

// sharedSidecarsError is the refusal of an export into outputDir in which
// each of pairs is two files whose .dvc files are one file there, on an
// output directory that ignores case when fold, and Unicode normalization
// when foldNorm. foldAssumed and normAssumed say which of those answers a
// failed probe assumed. It says why each pair is one file only as far as
// that is so (#2414 review): a reason that holds for no pair is left out,
// and a pair no named reason covers, such as a POSIX writer's a\b beside
// a/b on Windows, is said to be one name there.
func sharedSidecarsError(outputDir string, pairs [][2]dvcSidecar, fold, foldNorm, foldAssumed, normAssumed bool) error {
	folding := destFolding(fold, foldNorm)
	key := func(s dvcSidecar, c caseFolding, foldNorm bool) string {
		return foldedKey(rootName(outputDir, s.out), c, foldNorm)
	}
	var listed []string
	var byCase, byNorm, byTrim, byOther, spansVersions bool // what made a pair one file
	for _, p := range pairs {
		a, b := p[0], p[1]
		c := fold && key(a, keepsCase, foldNorm) != key(b, keepsCase, foldNorm)
		// Some names fold alike in either normalization form, ǰ (U+01F0)
		// and j + U+030C among them, so the folded keys can't tell that
		// normalization made the pair one: their one NFC form does.
		nf := foldNorm && (key(a, folding, false) != key(b, folding, false) ||
			a.out != b.out && norm.NFC.String(a.out) == norm.NFC.String(b.out))
		tr := foldedKey(a.out, folding, foldNorm) != foldedKey(b.out, folding, foldNorm)
		byCase, byNorm, byTrim = byCase || c, byNorm || nf, byTrim || tr
		byOther = byOther || !c && !nf && !tr
		if len(listed) == maxListedCollisions {
			continue
		}
		names := fmt.Sprintf("%s and %s", a.entry, b.entry)
		if a.depth != b.depth {
			older, newer := a, b
			if a.depth < b.depth {
				older, newer = b, a
			}
			names = fmt.Sprintf("%s (older) and %s (newer)", older.entry, newer.entry)
			spansVersions = true
		}
		if norm.NFC.String(a.entry) == norm.NFC.String(b.entry) {
			// They print alike, so they are spelled out too.
			names += fmt.Sprintf(", spelled %+q and %+q", a.entry, b.entry)
		}
		listed = append(listed, fmt.Sprintf("%s (%s and %s are one file there)", names, a.rel, b.rel))
	}
	if len(pairs) > maxListedCollisions {
		listed = append(listed, fmt.Sprintf("and %d more", len(pairs)-maxListedCollisions))
	}
	var ignored, why []string
	if byCase {
		ignored = append(ignored, ignores(foldAssumed, "case"))
	}
	if byNorm {
		ignored = append(ignored, ignores(normAssumed, "Unicode normalization (NFC/NFD)"))
	}
	if len(ignored) > 0 {
		why = append(why, "the output directory's file system "+strings.Join(ignored, " and "))
	}
	if byTrim {
		why = append(why, "Windows ignores trailing dots and spaces in a name")
	}
	if byOther {
		why = append(why, "the output directory's file system takes them as one name")
	}
	versions := ""
	if spansVersions {
		versions = "; a pair marked older and newer is an older version's name and a newer one's, a rename or two files"
	}
	return fmt.Errorf("refusing to write .dvc files to %s: %d pair(s) of files would share one .dvc file there, as %s, "+
		"so one file of each pair would have none (#2413): %s%s. No .dvc file was written. Export to a directory on a "+
		"volume that tells these names apart (most Linux file systems do). Or export a version without such a pair: "+
		"rename one file of each pair at the source if both are there, then upload a full version, with a plain upload "+
		"(a new dataset) or sync --force, as a sync without --track-deletes keeps an older version's name",
		outputDir, len(pairs), strings.Join(why, ", and "), strings.Join(listed, "; "), versions)
}
