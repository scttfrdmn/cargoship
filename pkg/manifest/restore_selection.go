package manifest

import (
	"maps"
	"os"
	"path/filepath"
)

// ProbeDestination asks, once, the probes of destDir that a restore of
// targets there asks (collisionsProbing): whether it ignores case and
// Unicode normalization, and, of a restore holding a pair of names its
// volume could alias, whether that volume makes 8.3 short names. It keeps
// their answers, so that the restore's pre-flight (UnwritableTargets,
// SkippedTargets) selects the files the restore writes by the answers
// BatchRestore then selects them by (restoreSelection, #3185). Each probe
// removes what it made there, as BatchRestore's do.
//
// A restore that isn't a dry run calls it before its pre-flight. A dry run
// doesn't: it writes nothing at destDir (#2112). Nor is a destDir that
// isn't there made to be probed: the pre-flight then leaves a file out only
// where every answer the probes can give leaves it out (supersededThere),
// and BatchRestore asks once it has made destDir. It returns se, for
// chaining.
func (se *SelectiveExtractor) ProbeDestination(targets []string, destDir string) *SelectiveExtractor {
	root, err := os.OpenRoot(destDir)
	if err != nil {
		return se
	}
	defer func() { _ = root.Close() }()
	_, _, _ = se.restoreSelection(root, destDir, se.resolveEntries(targets))
	return se
}

// resolveEntries is each of targets resolved (resolveEntry), by index.
func (se *SelectiveExtractor) resolveEntries(targets []string) []*FileEntry {
	entries := make([]*FileEntry, len(targets))
	for i, target := range targets {
		entries[i] = se.resolveEntry(target)
	}
	return entries
}

// restoreSelection decides which of entries a restore to destDir, which
// root holds, writes: it returns the names a newer version's name
// supersedes there (#1043), each mapped to the name that replaced it, and
// the copies it leaves out of the files one version holds under two
// spellings of its root (#1972), or the refusal of the restore
// (collisionsProbing). It decides by the answers of the probes of destDir
// taken before (ProbeDestination, an earlier restore there), or asks them
// now, and keeps them (#3185): the pre-flight (fetched) and BatchRestore
// select by the same answers.
func (se *SelectiveExtractor) restoreSelection(root *os.Root, destDir string, entries []*FileEntry) (
	superseded map[string]string, copies []leftOutCopy, err error) {
	a := se.keptProbes(destDir)
	if a == nil {
		a = se.askProbes(root)
		se.keepProbes(destDir, a)
	}
	probe := se.shortNamesProbe
	if se.probe != nil {
		probe = se.probe
	}
	return se.collisionsAnswered(destDir, entries, a, a.shortNames(probe(root, destDir)))
}

// keptProbes are the answers of the probes of destDir kept on se
// (keepProbes), or nil when none were taken.
func (se *SelectiveExtractor) keptProbes(destDir string) *destAnswers {
	se.probedMu.Lock()
	defer se.probedMu.Unlock()
	return se.probed[filepath.Clean(destDir)]
}

// keepProbes keeps a, the answers of the probes of destDir.
func (se *SelectiveExtractor) keepProbes(destDir string, a *destAnswers) {
	se.probedMu.Lock()
	defer se.probedMu.Unlock()
	if se.probed == nil {
		se.probed = make(map[string]*destAnswers)
	}
	se.probed[filepath.Clean(destDir)] = a
}

// fetched is entries, by index, with nil for each that a restore of them
// to destDir doesn't write under --newest-name-wins, as a newer version's
// name supersedes it there (supersededThere), so that a pre-flight judges
// only the files the restore writes, as it makes its selection first
// (#3185). It was refused, or kept under --skip-existing, by the pre-flight,
// and the restore counted it superseded. Without --newest-name-wins such a
// name refuses the whole restore (supersededError), and each is judged.
func (se *SelectiveExtractor) fetched(destDir string, entries []*FileEntry) []*FileEntry {
	if !se.newestNameWins {
		return entries
	}
	return withoutSuperseded(entries, se.supersededThere(destDir, entries))
}

// supersededThere is the names of entries a newer version's name supersedes
// at destDir (restoreSelection), for a pre-flight, which probes nothing: by
// the answers of the probes taken there (ProbeDestination), or, where none
// were, as in a dry run, or of a destination that isn't there yet, the names
// every answer the probes can give supersedes (probeAnswers). So a file is
// left out only where the restore leaves it out, and never on a guess,
// which would leave out of a Glacier retrieval a chunk the restore reads. A
// restore refused for every answer, by a collision, leaves out none.
func (se *SelectiveExtractor) supersededThere(destDir string, entries []*FileEntry) map[string]string {
	if a := se.keptProbes(destDir); a != nil {
		superseded, _, err := se.collisionsAnswered(destDir, entries, a, a.shortNames(nil))
		if err != nil {
			return nil
		}
		return superseded
	}
	var every map[string]string
	for i, a := range probeAnswers() {
		superseded, _, err := se.outputCollisions(destDir, entries, a.fold, a.foldNorm, nil, assumedAnswers{})
		if err != nil || len(superseded) == 0 {
			return nil
		}
		if i == 0 {
			every = superseded
			continue
		}
		maps.DeleteFunc(every, func(old, _ string) bool { return superseded[old] == "" })
	}
	return every
}
