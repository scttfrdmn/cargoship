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
// the answers they give, so that the restore's pre-flight (UnwritableTargets,
// SkippedTargets) selects the files the restore writes by the answers
// BatchRestore then selects them by (restoreSelection, #3185). Each probe
// removes what it made there, as BatchRestore's do. A probe that fails gives
// no answer, and none is kept for it: the pre-flight judges as though it
// hadn't asked, and BatchRestore asks again (#3185 round 2). The chunks a
// restore retrieves don't depend on any answer (RetrievedTargets).
//
// A restore that isn't a dry run calls it before its pre-flight, in the
// process that writes: restore, and restore jobs download, which asks
// again. A dry run doesn't: it writes nothing at destDir (#2112). Nor is a
// destDir that isn't there made to be probed: the pre-flight then leaves a
// file out only where every answer the probes can give leaves it out
// (supersededThere), and BatchRestore asks once it has made destDir. It
// returns se, for chaining.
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
// select by the same answers. #3185 round 2: only answers the probes gave
// are kept. One a failed probe assumed isn't (answered), so the next
// restore there asks again, and no name is left out by it
// (supersededOnAGuess).
func (se *SelectiveExtractor) restoreSelection(root *os.Root, destDir string, entries []*FileEntry) (
	superseded map[string]string, copies []leftOutCopy, err error) {
	a := se.keptProbes(destDir)
	if a == nil {
		a = se.askProbes(root)
		if a.answered() {
			se.keepProbes(destDir, a)
		}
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
// were, as in a dry run, of a destination that isn't there yet, or of one
// whose probe failed, the names every answer the probes can give supersedes
// (supersededEvery). So a file is left out only where the restore leaves it
// out, and never on a guess.
func (se *SelectiveExtractor) supersededThere(destDir string, entries []*FileEntry) map[string]string {
	if a := se.keptProbes(destDir); a != nil {
		superseded, _, err := se.collisionsAnswered(destDir, entries, a, a.shortNames(nil))
		if err != nil {
			return nil
		}
		return superseded
	}
	return se.supersededEvery(destDir, entries)
}

// supersededEvery is the names of entries a newer version's name supersedes
// at destDir by every answer its probes can give (probeAnswers), which no
// probe's answer changes. A restore refused for every answer, by a
// collision, leaves out none.
func (se *SelectiveExtractor) supersededEvery(destDir string, entries []*FileEntry) map[string]string {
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

// RetrievedTargets is each of targets, resolved as BatchRestore resolves
// them, whose chunks a restore of targets to destDir retrieves from Glacier,
// and counts and prices (ChunkKeysForPaths): decided by no probe's answer
// (#3185 round 2), as a dry run decides, in every process. Under
// --newest-name-wins it leaves out a name a newer version's supersedes only
// where every answer the probes can give supersedes it (supersededEvery),
// and of the rest, those UnwritableTargets refuses and SkippedTargets keeps,
// judged so. BatchRestore, whatever its probes answer, restore's and restore
// jobs download's alike, writes only files among them, so it reads no chunk
// the retrieval left out. It may retrieve one it then doesn't read: that of
// a name the probes' answers supersede there.
func (se *SelectiveExtractor) RetrievedTargets(targets []string, destDir string) []string {
	all := se.resolveEntries(targets)
	entries := all
	if se.newestNameWins {
		entries = withoutSuperseded(all, se.supersededEvery(destDir, all))
	}
	return se.judgedTargets(targets, destDir, all, entries, nil)
}

// WrittenTargets is each of targets, resolved as BatchRestore resolves them,
// that a restore of targets to destDir writes, as its pre-flight judges it
// (#3185 round 3): under --newest-name-wins, but for the names a newer
// version's supersedes there, by the answers of the probes taken there
// (fetched, ProbeDestination), and of the rest, but for those
// UnwritableTargets refuses, SkippedTargets keeps, and the copies the
// restore leaves out (#1972). Each is among RetrievedTargets: what a restore
// counts as a file it reads, of the chunks it retrieved.
func (se *SelectiveExtractor) WrittenTargets(targets []string, destDir string) []string {
	all := se.resolveEntries(targets)
	return se.judgedTargets(targets, destDir, all, se.fetched(destDir, all), se.copiesLeftOut(all))
}

// judgedTargets is each of targets, resolved as all, whose entry in entries,
// those of all the restore writes, is there, and that UnwritableTargets
// doesn't refuse, nor SkippedTargets keep, judged so, nor leftOut holds.
func (se *SelectiveExtractor) judgedTargets(targets []string, destDir string, all, entries []*FileEntry,
	leftOut map[string]bool) []string {
	gone := make(map[string]bool)
	for _, r := range se.unwritableOf(targets, destDir, all, entries) {
		gone[r.Target] = true
	}
	for _, t := range se.keptOf(targets, destDir, entries) {
		gone[t] = true
	}
	var judged []string
	for i, target := range targets {
		if e := entries[i]; e != nil && !gone[target] && !leftOut[e.Path] {
			judged = append(judged, target)
		}
	}
	return judged
}

// SetDestinationProbes has se take caseProbe's answer, where it is set, for
// whether a restore's destination ignores case (caseInsensitive), and
// normProbe's for whether it ignores Unicode normalization
// (normalizationInsensitive), in place of the probes that ask it there: for
// a test of a caller, whose destination's answers it can't choose (#3185
// round 2). An error is a probe that failed, with the answer it assumed.
// Returns the receiver for chaining.
func (se *SelectiveExtractor) SetDestinationProbes(caseProbe, normProbe func(*os.Root) (bool, error)) *SelectiveExtractor {
	se.caseProbe, se.normProbe = caseProbe, normProbe
	return se
}
