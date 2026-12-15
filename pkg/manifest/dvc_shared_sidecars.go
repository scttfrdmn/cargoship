package manifest

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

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
	type sidecar struct{ entry, rel, out string }
	var sidecars []sidecar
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
		sidecars = append(sidecars, sidecar{entry: e.Path, rel: rel, out: filepath.Join(outputDir, filepath.FromSlash(rel))})
	}
	key := func(s sidecar, c caseFolding, foldNorm bool) string {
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

	probeCase, probeNorm := caseInsensitive, normalizationInsensitive
	if opts.caseProbe != nil {
		probeCase = opts.caseProbe
	}
	if opts.normProbe != nil {
		probeNorm = opts.normProbe
	}
	fold, foldErr := probeCase(root)
	foldNorm, normErr := probeNorm(root)
	folding := destFolding(fold, foldNorm)

	owner := make(map[string]sidecar, len(sidecars))
	var pairs []string
	n := 0
	var byCase, byNorm, byTrim bool // what made a pair one file
	for _, s := range sidecars {
		k := key(s, folding, foldNorm)
		prev, ok := owner[k]
		if !ok {
			owner[k] = s
			continue
		}
		if prev.rel == s.rel {
			continue
		}
		n++
		if len(pairs) < maxListedCollisions {
			pairs = append(pairs, fmt.Sprintf("%s and %s (%s and %s are one file there)", prev.entry, s.entry, prev.rel, s.rel))
		}
		byCase = byCase || fold && key(prev, keepsCase, foldNorm) != key(s, keepsCase, foldNorm)
		byNorm = byNorm || foldNorm && key(prev, folding, false) != key(s, folding, false)
		byTrim = byTrim || foldedKey(prev.out, folding, foldNorm) != foldedKey(s.out, folding, foldNorm)
	}
	if n == 0 {
		return nil
	}
	if n > maxListedCollisions {
		pairs = append(pairs, fmt.Sprintf("and %d more", n-maxListedCollisions))
	}
	var ignored, why []string
	if byCase {
		ignored = append(ignored, ignores(fold && foldErr != nil, "case"))
	}
	if byNorm {
		ignored = append(ignored, ignores(foldNorm && normErr != nil, "Unicode normalization (NFC/NFD)"))
	}
	if len(ignored) > 0 {
		why = append(why, "the output directory's file system "+strings.Join(ignored, " and "))
	}
	if byTrim || len(why) == 0 {
		why = append(why, "Windows ignores trailing dots and spaces in a name")
	}
	return fmt.Errorf("refusing to write .dvc files to %s: %d pair(s) of files would share one .dvc file there, as %s, "+
		"so one file of each pair would have none (#2413): %s. No .dvc file was written; export to a directory on a volume "+
		"that tells these names apart (most Linux file systems do), or rename one file of each pair at the source and "+
		"upload it again", outputDir, n, strings.Join(why, ", and "), strings.Join(pairs, "; "))
}
