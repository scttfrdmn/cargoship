package manifest

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestMergeChain_RecaseModel is the model test #2728's review round 5 asked
// for, after five rounds each found a new hole in the rule that hides an
// older name of a file a newer version renamed only in case (recaseLedger).
// It generates chains of two to six versions of one source, whose names at
// two places differ only in case, and tracks each file's identity as the
// source holds it under each version's case rule. Each version's source
// keeps case, ignores it, or records nothing (as before v0.54.0). Between
// versions the source changes files, deletes them, creates them, re-adds a
// deleted name and renames files only in case, and a source that now ignores
// case keeps one name at each place. Each version records what changed, and
// each file the records show at its name with no S3Key, a failed run's
// entry, or not at all, as a sync uploads it again (#902): stored entries,
// entries with no S3Key, and, when it tracks deletes, tombstones. A chain is
// sometimes compacted, as a prune compacts its oldest kept version, into a
// merged view, which holds no entry without an S3Key. Then, as of each
// version:
//
//	(a) MergeChain hides an entry as renamed only when the file the generator
//	    says it holds is the one the successor it names holds;
//	(b) a prune counts a pruned entry kept under another name (keptFolded)
//	    only when a kept view holds that file;
//	(c) the view holds every file the source holds that a version stored
//	    under its name since that name's last tombstone, or a file no
//	    record tells from it (lineage).
//
// A file is also the one a newer entry at any of its names holds, until a
// tombstone (lineage): no record tells a change from a delete and a
// re-create at one name, so the merge has always taken the newer entry for
// the file, a prune included. By the same token the generator drops a chain
// in which a version whose source ignores case first records a file at a
// place where the records still show another, under another spelling, that
// the source no longer holds there: deleted without a tombstone, say, and
// the new one created. Every record of that is the record of a rename in
// case, which is what #2703 hides. A compaction makes one of those too: a
// file that only an entry with no S3Key showed is new to the records after
// it, and the version after it records it again, maybe beside another
// file's tombstone the scan didn't record.
//
// -short runs a fixed seed. CARGOSHIP_RECASE_MODEL_RUNS sets how many chains
// to run, and CARGOSHIP_RECASE_MODEL_SEED the seed.
func TestMergeChain_RecaseModel(t *testing.T) {
	runs, seed := 2000, uint64(2728)
	if !testing.Short() {
		runs = 20000
	}
	if s := os.Getenv("CARGOSHIP_RECASE_MODEL_RUNS"); s != "" {
		n, err := strconv.Atoi(s)
		require.NoError(t, err, "CARGOSHIP_RECASE_MODEL_RUNS")
		runs = n
	}
	if s := os.Getenv("CARGOSHIP_RECASE_MODEL_SEED"); s != "" {
		n, err := strconv.ParseUint(s, 10, 64)
		require.NoError(t, err, "CARGOSHIP_RECASE_MODEL_SEED")
		seed = n
	}
	var total recaseModelStats
	for r := uint64(0); total.chains < runs; r++ {
		m := genRecaseModel(rand.New(rand.NewPCG(seed, r)))
		if m == nil {
			total.dropped++
			continue
		}
		total.chains++
		st, msg := m.check()
		if msg != "" {
			t.Fatalf("seed %d, run %d: %s\n%s", seed, r, msg, m.describe())
		}
		total.hides += st.hides
		total.kept += st.kept
		total.compacted += st.compacted
	}
	// So a change that leaves the rule nothing to hide shows.
	t.Logf("seed %d: %d chains (%d dropped), %d compacted; %d entries hidden as renamed, %d counted kept renamed by a prune",
		seed, total.chains, total.dropped, total.compacted, total.hides, total.kept)
	require.Positive(t, total.hides, "the model renames nothing")
	require.Positive(t, total.kept, "the model's prunes keep nothing renamed")
}

// recaseModelStats is what the model test exercised.
type recaseModelStats struct{ chains, dropped, hides, kept, compacted int }

// recaseModelPlaces are the model's places, each the spellings of one name
// that differ only in case.
var recaseModelPlaces = [][]string{{"a.txt", "A.txt", "a.TXT"}, {"b", "B"}}

// modelFile is a file of the model's source: its identity, and how many
// times it changed.
type modelFile struct{ id, rev int }

// recaseModel is a generated chain, oldest first, and the source each of its
// versions read, by upload ID.
type recaseModel struct {
	versions  []*Manifest
	states    map[string]map[string]modelFile
	log       []string
	compacted bool
}

// genRecaseModel generates a recaseModel from rng, or nil for a chain whose
// history no record tells from a rename in case (see the test's doc).
func genRecaseModel(rng *rand.Rand) *recaseModel {
	m := &recaseModel{states: map[string]map[string]modelFile{}}
	state := map[string]modelFile{}
	var prev map[string]modelFile
	// known is, by name, the file the records last show there, until a
	// tombstone, and stored whether the entry that shows it is stored.
	type knownFile struct {
		id     int
		stored bool
	}
	known := map[string]knownFile{}
	recorded := map[int]bool{} // the files the records show
	nextID := 1
	placeOf := func(name string) int {
		for p, names := range recaseModelPlaces {
			if slices.Contains(names, name) {
				return p
			}
		}
		panic("no place for " + name)
	}
	at := func(p int) []string {
		var out []string
		for _, n := range recaseModelPlaces[p] {
			if _, ok := state[n]; ok {
				out = append(out, n)
			}
		}
		return out
	}
	present := func() []string {
		out := slices.Collect(maps.Keys(state))
		sort.Strings(out)
		return out
	}
	n := 2 + rng.IntN(5)
	compactAt := 0
	if n > 2 && rng.IntN(4) == 0 {
		compactAt = 2 + rng.IntN(n-2) // 2..n-1, so a version builds on it
	}
	for v := 1; v <= n; v++ {
		var folds *bool // nil, one time in ten: it records nothing, as before v0.54.0
		if r := rng.IntN(10); r > 0 {
			b := r <= 5
			folds = &b
		}
		ignores := folds != nil && *folds
		tracked := rng.IntN(2) == 0
		var events []string
		renamedFrom := map[string]bool{}
		if ignores {
			// The source moved to one that ignores case: one name of each
			// place stays.
			for p := range recaseModelPlaces {
				names := at(p)
				if len(names) < 2 {
					continue
				}
				keep := names[rng.IntN(len(names))]
				for _, name := range names {
					if name != keep {
						delete(state, name)
						events = append(events, "collapse "+name)
					}
				}
			}
		}
		ops := rng.IntN(4)
		if v == 1 {
			ops = 1 + rng.IntN(4)
		}
		for range ops {
			names := present()
			switch op := rng.IntN(20); {
			case op < 5: // change
				if len(names) > 0 {
					name := names[rng.IntN(len(names))]
					f := state[name]
					f.rev++
					state[name] = f
					events = append(events, "change "+name)
				}
			case op < 8: // delete
				if len(names) > 0 {
					name := names[rng.IntN(len(names))]
					delete(state, name)
					events = append(events, "delete "+name)
				}
			case op < 13: // create, or re-add a deleted name
				p := rng.IntN(len(recaseModelPlaces))
				name := recaseModelPlaces[p][rng.IntN(len(recaseModelPlaces[p]))]
				if _, ok := state[name]; ok || ignores && len(at(p)) > 0 {
					continue // one name at a place where case is ignored
				}
				state[name] = modelFile{id: nextID}
				events = append(events, fmt.Sprintf("create %s as f%d", name, nextID))
				nextID++
			default: // rename in case
				if len(names) == 0 {
					continue
				}
				from := names[rng.IntN(len(names))]
				p := placeOf(from)
				to := recaseModelPlaces[p][rng.IntN(len(recaseModelPlaces[p]))]
				if _, ok := state[to]; ok || to == from {
					continue
				}
				f := state[from]
				if rng.IntN(2) == 0 {
					f.rev++
				}
				delete(state, from)
				state[to] = f
				renamedFrom[from] = true
				events = append(events, "rename "+from+" to "+to)
			}
		}

		// What the version records: each file new or changed since the last
		// scan, and, as a sync does (#902), each the records show at its name
		// only unstored, or not at all.
		var files []FileEntry
		for _, name := range present() {
			f := state[name]
			old, had := prev[name]
			k, shown := known[name]
			if v > 1 && had && old == f && shown && k.stored && k.id == f.id {
				continue
			}
			e := FileEntry{Path: recaseModelRoot + "/" + name, Size: int64(f.rev + 1), Checksum: modelID(f.id)}
			if rng.IntN(7) != 0 {
				e.S3Key = fmt.Sprintf("v%d/%s/f%d.%d", v, name, f.id, f.rev)
			}
			files = append(files, e)
		}
		var deleted []string
		if tracked {
			for _, name := range slices.Sorted(maps.Keys(prev)) { // in order, so a seed draws one chain
				if _, ok := state[name]; ok {
					continue
				}
				if renamedFrom[name] && ignores && rng.IntN(2) == 0 {
					continue // its scan read the old name through the new one
				}
				deleted = append(deleted, recaseModelRoot+"/"+name)
			}
			sort.Strings(deleted)
		}
		// A file new to the records, first recorded at a place where they
		// still show another, under another spelling, that the source no
		// longer holds there, on a source that ignores case: no record tells
		// that from a rename in case (see the test's doc).
		for _, e := range files {
			name := strings.TrimPrefix(e.Path, recaseModelRoot+"/")
			id := state[name].id
			for x, was := range known {
				if ignores && !recorded[id] && x != name && placeOf(x) == placeOf(name) && state[x].id != was.id {
					return nil
				}
			}
		}
		for _, p := range deleted {
			delete(known, strings.TrimPrefix(p, recaseModelRoot+"/"))
		}
		for _, e := range files {
			name := strings.TrimPrefix(e.Path, recaseModelRoot+"/")
			known[name] = knownFile{id: state[name].id, stored: e.S3Key != ""}
			recorded[state[name].id] = true
		}
		prevID := ""
		if len(m.versions) > 0 {
			prevID = m.versions[len(m.versions)-1].UploadID
		}
		mv := datasetVersion(v, prevID, &tracked, files, deleted...)
		mv.SourcePath, mv.SourceFoldsCase = recaseModelRoot, folds
		m.versions = append(m.versions, mv)
		m.states[mv.UploadID] = maps.Clone(state)
		m.log = append(m.log, fmt.Sprintf("v%d: %s", v, strings.Join(events, ", ")))
		prev = maps.Clone(state)

		if v == compactAt {
			// A prune compacted the versions so far into this one, as it
			// writes a compaction: the merged view, which holds no entry
			// without an S3Key, with its one answer of whether the source
			// ignores case. The records show only what it holds.
			chain := slices.Clone(m.versions)
			slices.Reverse(chain)
			eff := MergeChain(chain)
			c := *mv
			c.PreviousManifestID = ""
			c.SyncType = SyncTypeFull
			c.Files = slices.Clone(eff.Files)
			c.DeletedPaths = nil
			c.SourceFoldsCase = eff.SourceFoldsCase
			m.versions = []*Manifest{&c}
			m.log = append(m.log, fmt.Sprintf("compacted v1..v%d into %s", v, c.UploadID))
			m.compacted = true
			known, recorded = map[string]knownFile{}, map[int]bool{}
			for _, f := range c.Files {
				id, err := strconv.Atoi(strings.TrimPrefix(f.Checksum, "f"))
				if err != nil {
					panic(err)
				}
				known[strings.TrimPrefix(f.Path, recaseModelRoot+"/")] = knownFile{id: id, stored: true}
				recorded[id] = true
			}
		}
	}
	return m
}

// recaseModelRoot is the model's source root.
const recaseModelRoot = "/src"

// modelID is how an entry records the identity of the file it holds.
func modelID(id int) string { return "f" + strconv.Itoa(id) }

// lineage is the files no record tells from the one chain[depth].Files[i]
// holds: that one, at each name the source gave it since, and each file a
// newer entry holds at one of those names, until a tombstone of the name,
// and so on. A file deleted without a tombstone and another created at its
// name read as the file, changed.
func lineage(chain []*Manifest, depth, i int) map[string]bool {
	ids := map[string]bool{chain[depth].Files[i].Checksum: true}
	names := map[string]bool{chain[depth].Files[i].Path: true}
	for d := depth - 1; d >= 0; d-- {
		for _, p := range chain[d].DeletedPaths {
			delete(names, p)
		}
		for grew := true; grew; {
			grew = false
			for _, f := range chain[d].Files {
				if names[f.Path] != ids[f.Checksum] {
					ids[f.Checksum], names[f.Path], grew = true, true, true
				}
			}
		}
	}
	return ids
}

// heldFiles is the files a view holds.
func heldFiles(eff *Manifest) map[string]bool {
	out := map[string]bool{}
	for _, f := range eff.Files {
		if f.S3Key != "" {
			out[f.Checksum] = true
		}
	}
	return out
}

// check returns what m breaks of the test's properties, or "", and what it
// exercised.
func (m *recaseModel) check() (st recaseModelStats, msg string) {
	if m.compacted {
		st.compacted = 1
	}
	for a := range m.versions {
		chain := slices.Clone(m.versions[:a+1])
		slices.Reverse(chain)
		var hidden [][2]entryAt
		eff := mergeChain(chain, func(depth, i int, succ entryAt) {
			hidden = append(hidden, [2]entryAt{{depth, i}, succ})
		})
		st.hides += len(hidden)
		// (a)
		for _, h := range hidden {
			e, s := chain[h[0].depth].Files[h[0].i], chain[h[1].depth].Files[h[1].i]
			if !lineage(chain, h[0].depth, h[0].i)[s.Checksum] {
				return st, fmt.Sprintf("(a) as of %s, %s's %s (%s) is hidden as renamed to %s's %s (%s), another file",
					chain[0].UploadID, chain[h[0].depth].UploadID, e.Path, e.Checksum, chain[h[1].depth].UploadID, s.Path, s.Checksum)
			}
		}
		// (c): of the newest stored entry of each file the source holds,
		// under its name, since that name's last tombstone.
		held := heldFiles(eff)
		source := m.states[chain[0].UploadID]
		for _, name := range slices.Sorted(maps.Keys(source)) {
			f := source[name]
			id, p := modelID(f.id), recaseModelRoot+"/"+name
			newest := entryAt{-1, -1}
			for d := len(chain) - 1; d >= 0; d-- {
				if slices.Contains(chain[d].DeletedPaths, p) {
					newest = entryAt{-1, -1}
				}
				for i, e := range chain[d].Files {
					if e.Path == p && e.Checksum == id && e.S3Key != "" {
						newest = entryAt{d, i}
					}
				}
			}
			if newest.depth < 0 {
				continue
			}
			found := false
			for f := range lineage(chain, newest.depth, newest.i) {
				found = found || held[f]
			}
			if !found {
				return st, fmt.Sprintf("(c) as of %s, the source holds %s (%s), stored under that name, and the view doesn't: %v",
					chain[0].UploadID, p, id, pathsOf(eff))
			}
		}
	}

	// (b)
	ctx := context.Background()
	byID := map[string]*Manifest{}
	for _, v := range m.versions {
		byID[v.UploadID] = v
	}
	fetch := chainFetch(byID)
	for n := 1; n < len(m.versions); n++ {
		plan, err := PlanKeepLast(ctx, m.versions, n, fetch)
		if err != nil {
			return st, "plan: " + err.Error()
		}
		if _, err := plan.DroppedPaths(ctx, fetch); err != nil {
			return st, "dropped paths: " + err.Error()
		}
		at := restoredAt{}
		st.kept += len(plan.keptFolded)
		keys := slices.SortedFunc(maps.Keys(plan.keptFolded), func(a, b recasedAt) int {
			return strings.Compare(a.version+"\x00"+a.place, b.version+"\x00"+b.place)
		})
		for _, k := range keys {
			pruned := byID[k.version]
			ok := false
			for _, kept := range plan.Keep {
				chain, err := ResolveChain(ctx, kept, fetch)
				if err != nil {
					return st, "resolve: " + err.Error()
				}
				depth := slices.Index(chain, pruned)
				if depth < 0 {
					continue
				}
				held := heldFiles(MergeChain(chain))
				for i, f := range pruned.Files {
					if f.S3Key == "" || at.of(pruned, f.Path) != k.place {
						continue
					}
					for id := range lineage(chain, depth, i) {
						ok = ok || held[id]
					}
				}
			}
			if !ok {
				return st, fmt.Sprintf("(b) keeping the newest %d, the prune counts %s's %s kept under another name, and no kept view holds its file",
					n, k.version, k.place)
			}
		}
	}
	return st, ""
}

// pathsOf is the paths and files of a view, for a message.
func pathsOf(eff *Manifest) []string {
	var out []string
	for _, f := range eff.Files {
		out = append(out, f.Path+"="+f.Checksum)
	}
	return out
}

// describe is m, for a failure's message.
func (m *recaseModel) describe() string {
	var b strings.Builder
	b.WriteString(strings.Join(m.log, "\n"))
	b.WriteString("\nchain, oldest first:\n")
	for _, v := range m.versions {
		folds := "nil"
		if v.SourceFoldsCase != nil {
			folds = strconv.FormatBool(*v.SourceFoldsCase)
		}
		fmt.Fprintf(&b, "  %s folds=%s tracked=%v:", v.UploadID, folds, v.TrackDeletes != nil && *v.TrackDeletes)
		for _, f := range v.Files {
			s := "stored"
			if f.S3Key == "" {
				s = "unstored"
			}
			fmt.Fprintf(&b, " %s=%s(%s)", f.Path, f.Checksum, s)
		}
		for _, p := range v.DeletedPaths {
			fmt.Fprintf(&b, " -%s", p)
		}
		b.WriteString("\n")
	}
	return b.String()
}
