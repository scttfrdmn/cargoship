package manifest

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"reflect"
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
// merged view (MergeView), which holds the entries with no S3Key the rule
// still counts (round 6, #2747), apart from its files (round 7). Then, as of
// each version:
//
//	(a) MergeChain hides an entry as renamed only when the file the generator
//	    says it holds is the one the successor it names holds;
//	(b) a prune counts a pruned entry kept under another name (keptFolded)
//	    only when a kept view holds that file;
//	(c) the view holds every file the source holds that a version stored
//	    under its name since that name's last tombstone, or the rename (a)
//	    checks that took the file from it, or a file no record tells from
//	    it (lineage);
//	(d) at each split of the chain, the merge over the older part's view,
//	    as a fleet writer's manifest cache saves it and as a prune compacts
//	    it, and over a cache updated each cycle, holds and hides what the
//	    merge of the chain does, and a prune over the compaction judges each
//	    entry of it as one over the chain does (#2728 review round 6);
//	(e) each stored entry the view holds is the newest at its path since
//	    the path's last tombstone;
//	(f) a chain under a UNC root merges as under a POSIX one;
//	(g) a view's files are MergeChain's, and a reader of the older part's
//	    compaction alone, or of the cache, finds every entry a reader of the
//	    chain finds, and no other, and the validator judges the compaction
//	    as it judges MergeChain's view: the entries with no S3Key the view
//	    keeps for the rule are no files of it (#2728 review round 7);
//	(h) a delete's plan (DroppedPathsByEntries) that reads every version
//	    drops what a prune keeping the newest n does (round 8).
//
// Each version records a root: mostly the files', as spelled or with a
// trailing slash, and now and then none, one above its files, or one they
// are outside of as a root is compared (round 6).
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
// file that only an entry it no longer holds showed is new to the records
// after it.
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
		total.views += st.views
		total.uncHides += st.uncHides
	}
	// So a change that leaves the rule nothing to hide shows.
	t.Logf("seed %d: %d chains (%d dropped), %d compacted; %d entries hidden as renamed, %d counted kept renamed by a prune, "+
		"%d merges over a view, %d entries hidden under a UNC root",
		seed, total.chains, total.dropped, total.compacted, total.hides, total.kept, total.views, total.uncHides)
	require.Positive(t, total.hides, "the model renames nothing")
	require.Positive(t, total.kept, "the model's prunes keep nothing renamed")
	require.Positive(t, total.views, "the model merges over no view")
	require.Positive(t, total.uncHides, "the model renames nothing under a UNC root")
}

// recaseModelStats is what the model test exercised.
type recaseModelStats struct{ chains, dropped, hides, kept, compacted, views, uncHides int }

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
				e.ObjectETag, e.Mode = "e", new(uint32(0o644)) // #3170: as a direct upload records it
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
			// #1004: now and then a version records a file it couldn't
			// store deleted too, as a separator mismatch did (#2728 review
			// round 7).
			for _, e := range files {
				if e.S3Key == "" && rng.IntN(4) == 0 && !slices.Contains(deleted, e.Path) {
					deleted = append(deleted, e.Path)
					events = append(events, "record "+strings.TrimPrefix(e.Path, recaseModelRoot+"/")+" deleted too")
				}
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
		mv := datasetVersion(v, prevID, tracked, files, deleted...)
		mv.SourcePath, mv.SourceFoldsCase = modelRoot(rng), folds
		m.versions = append(m.versions, mv)
		m.states[mv.UploadID] = maps.Clone(state)
		m.log = append(m.log, fmt.Sprintf("v%d: %s", v, strings.Join(events, ", ")))
		prev = maps.Clone(state)

		if v == compactAt {
			// A prune compacted the versions so far into this one, as it
			// writes a compaction: the merged view (MergeView), with its one
			// answer of whether the source ignores case. The records show
			// only what it holds.
			chain := slices.Clone(m.versions)
			slices.Reverse(chain)
			eff := modelView(chain)
			c := asModelCompaction(eff)
			m.versions = []*Manifest{c}
			m.log = append(m.log, fmt.Sprintf("compacted v1..v%d into %s", v, c.UploadID))
			m.compacted = true
			known, recorded = map[string]knownFile{}, map[int]bool{}
			for _, f := range slices.Concat(c.Files, c.UnstoredFiles) {
				id, err := strconv.Atoi(strings.TrimPrefix(f.Checksum, "f"))
				if err != nil {
					panic(err)
				}
				known[strings.TrimPrefix(f.Path, recaseModelRoot+"/")] = knownFile{id: id, stored: f.S3Key != ""}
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
		}, false)
		st.hides += len(hidden)
		// (e)
		if msg := newestAtEach(chain, eff); msg != "" {
			return st, msg
		}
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
			// #2728 review round 6: or since a rename the merge proved, which
			// (a) checks, ended the name, as a tombstone does: no view holds
			// an entry its merge hid, so the merge over one can't bring it
			// back, and (d) holds the merge of the chain to that.
			if newest.depth < 0 || slices.ContainsFunc(hidden, func(h [2]entryAt) bool { return h[0] == newest }) {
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
		dropped, err := plan.DroppedPaths(ctx, fetch)
		if err != nil {
			return st, "dropped paths: " + err.Error()
		}
		// (h) a delete's plan that reads the pruned versions too, as each
		// kept chain then reaches a version it doesn't keep, judges as the
		// prune's does (#2728 review round 8).
		del := &PrunePlan{Keep: plan.Keep, Prune: plan.Prune}
		byEntries, err := del.DroppedPathsByEntries(ctx, fetch, nil)
		if err != nil {
			return st, "dropped paths by entries: " + err.Error()
		}
		if !slices.Equal(byEntries, dropped) {
			return st, fmt.Sprintf("(h) keeping the newest %d, a delete's plan drops %v, and the prune's %v", n, byEntries, dropped)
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
	if msg := m.checkViews(&st); msg != "" {
		return st, msg
	}
	return st, m.checkUNC(&st)
}

// newestAtEach checks (e) of eff, chain's view: each stored entry it holds
// is the newest stored entry at its path since the path's last tombstone.
// Hiding a name renamed in case never brings back an older entry's bytes.
func newestAtEach(chain []*Manifest, eff *Manifest) string {
	for _, f := range eff.Files {
		if f.S3Key == "" {
			continue
		}
		newest := ""
	walk:
		for _, v := range chain {
			for _, e := range v.Files {
				if e.Path == f.Path && e.S3Key != "" {
					newest = e.S3Key
					break walk
				}
			}
			if slices.Contains(v.DeletedPaths, f.Path) {
				break
			}
		}
		if newest != f.S3Key {
			return fmt.Sprintf("(e) as of %s, the view holds %s as %s, and the newest entry of it since a tombstone is %q",
				chain[0].UploadID, f.Path, f.S3Key, newest)
		}
	}
	return ""
}

// modelView is the view of chain a later merge builds on: the one a fleet
// writer's manifest cache saves (cacheEffective) and a prune compacts
// (compactVersion).
func modelView(chain []*Manifest) *Manifest {
	return MergeView(chain)
}

// roundTrip is m as stored and read back, so with only what a manifest
// records.
func roundTrip(m *Manifest) *Manifest {
	data, err := m.ToJSON()
	if err != nil {
		panic(err)
	}
	out, err := FromJSON(data)
	if err != nil {
		panic(err)
	}
	return out
}

// asModelCompaction is view as a prune stores it as a compaction
// (asCompaction): a full version, of the upload of its newest version.
func asModelCompaction(view *Manifest) *Manifest {
	c := roundTrip(view)
	c.PreviousManifestID = ""
	c.SyncType = SyncTypeFull
	return c
}

// modelRoot draws the root a version records: its files' root mostly, as
// spelled or with a trailing slash, and now and then none, one above its
// files, or one its files are outside of as a root is compared, with its
// case (#2728 review round 6).
func modelRoot(rng *rand.Rand) string {
	switch rng.IntN(20) {
	case 0:
		return ""
	case 1:
		return recaseModelRoot + "/"
	case 2:
		return "/"
	case 3:
		return strings.ToUpper(recaseModelRoot)
	}
	return recaseModelRoot
}

// modelHead is chain's view, as its stored entries, each path=file@key in
// order, and the entries it hides as renamed, by key, each the key of its
// successor.
func modelHead(chain []*Manifest) (files []string, hid map[string]string) {
	hid = map[string]string{}
	eff := mergeChain(chain, func(depth, i int, succ entryAt) {
		hid[chain[depth].Files[i].S3Key] = chain[succ.depth].Files[succ.i].S3Key
	}, false)
	for _, f := range eff.Files {
		if f.S3Key != "" {
			files = append(files, f.Path+"="+f.Checksum+"@"+f.S3Key)
		}
	}
	sort.Strings(files)
	return files, hid
}

// newestFirstOf is versions[:n], newest first, as ResolveChain returns a chain.
func newestFirstOf(versions []*Manifest, n int) []*Manifest {
	c := slices.Clone(versions[:n])
	slices.Reverse(c)
	return c
}

// checkViews checks (d) of m: at each split of its chain, the merge over
// the older part's view, as a fleet writer's manifest cache saves it and as
// a prune compacts it, holds what the merge of the whole chain does and
// hides the entries it does, and a prune over the compaction judges each
// entry of it as one over the chain judges that entry. So does the merge
// over a cache a writer updates each cycle.
func (m *recaseModel) checkViews(st *recaseModelStats) string {
	for s := 1; s < len(m.versions); s++ {
		older := newestFirstOf(m.versions, s)
		bases := []struct {
			name string
			m    *Manifest
		}{{"the cached view", roundTrip(modelView(older))}, {"the compaction", asModelCompaction(modelView(older))}}
		if msg := readsAsTheChain(older, bases[1].m, "the compaction"); msg != "" {
			return msg
		}
		if msg := validatesAsTheChain(older, bases[1].m); msg != "" {
			return msg
		}
		for a := s; a < len(m.versions); a++ {
			whole := newestFirstOf(m.versions, a+1)
			want, wantHid := modelHead(whole)
			for _, b := range bases {
				chain := append(slices.Clone(whole[:a-s+1]), b.m)
				got, gotHid := modelHead(chain)
				if !slices.Equal(got, want) {
					return fmt.Sprintf("(d) as of %s over %s of %s, the view holds %v, and over the chain %v",
						chain[0].UploadID, b.name, b.m.UploadID, got, want)
				}
				in := map[string]bool{}
				for _, v := range chain {
					for _, f := range v.Files {
						in[f.S3Key] = true
					}
				}
				hid := maps.Clone(wantHid)
				maps.DeleteFunc(hid, func(k, _ string) bool { return !in[k] })
				if !maps.Equal(gotHid, hid) {
					return fmt.Sprintf("(d) as of %s over %s of %s, the merge hides %v as renamed, and over the chain %v",
						chain[0].UploadID, b.name, b.m.UploadID, gotHid, hid)
				}
				st.views++
			}
		}
		if msg := m.checkCompactedPrunes(s, bases[1].m); msg != "" {
			return msg
		}
	}
	cached := m.versions[0]
	for a := 1; a < len(m.versions); a++ {
		chain := []*Manifest{m.versions[a], cached}
		got, _ := modelHead(chain)
		want, _ := modelHead(newestFirstOf(m.versions, a+1))
		if !slices.Equal(got, want) {
			return fmt.Sprintf("(d) as of %s over the cache each cycle updates, the view holds %v, and over the chain %v",
				chain[0].UploadID, got, want)
		}
		cached = roundTrip(modelView(chain))
		if msg := readsAsTheChain(newestFirstOf(m.versions, a+1), cached, "the cache"); msg != "" {
			return msg
		}
	}
	return ""
}

// validatesAsTheChain checks (g) of compacted, the compaction of chain: the
// validator verify runs on each version judges it as it judges the
// compaction a release before v0.55.0 stored, MergeChain's view (#2728
// review round 7). The model's versions record no chunks or shards, so it
// fails both the same way; what the view keeps for the rule must add no
// failure.
func validatesAsTheChain(chain []*Manifest, compacted *Manifest) string {
	verdict := func(m *Manifest) string {
		r := NewValidator(m).Validate()
		var errs []string
		for _, e := range r.Errors {
			errs = append(errs, e.Message)
		}
		slices.Sort(errs)
		return fmt.Sprintf("valid=%v %q", r.Valid, errs)
	}
	if got, want := verdict(compacted), verdict(asModelCompaction(MergeChain(chain))); got != want {
		return fmt.Sprintf("(g) as of %s, the validator judges the compaction %s, and MergeChain's view as a compaction %s",
			chain[0].UploadID, got, want)
	}
	return ""
}

// readsAsTheChain checks (g) of view, a view of chain (MergeView) as it is
// stored, which a reader of the dataset may read alone: what a reader lists,
// verifies and restores of it, every entry of its files, is MergeChain's of
// chain (#2728 review round 7).
func readsAsTheChain(chain []*Manifest, view *Manifest, what string) string {
	if got, want := MergeView(chain).Files, MergeChain(chain).Files; !reflect.DeepEqual(got, want) {
		return fmt.Sprintf("(g) as of %s, the view's files are %v, and MergeChain's %v", chain[0].UploadID, got, want)
	}
	files := func(m *Manifest) []string {
		out := []string{}
		for _, f := range m.Files {
			out = append(out, f.Path+"="+f.Checksum+"@"+f.S3Key)
		}
		slices.Sort(out)
		return out
	}
	if got, want := files(MergeChain([]*Manifest{view})), files(MergeChain(chain)); !slices.Equal(got, want) {
		return fmt.Sprintf("(g) as of %s, a reader of %s alone finds %v, and of the chain %v", chain[0].UploadID, what, got, want)
	}
	return ""
}

// modelVerdict is how a prune judges a pruned entry: it drops the entry's
// file, or keeps it renamed only in case (keptFolded).
type modelVerdict struct{ dropped, folded bool }

// pruneVerdicts is, by key, how a prune keeping the newest n of versions
// judges each stored entry of the versions it prunes, at its place.
func pruneVerdicts(versions []*Manifest, n int) (map[string]modelVerdict, map[string]string, error) {
	ctx := context.Background()
	byID := map[string]*Manifest{}
	for _, v := range versions {
		byID[v.UploadID] = v
	}
	fetch := chainFetch(byID)
	plan, err := PlanKeepLast(ctx, versions, n, fetch)
	if err != nil {
		return nil, nil, fmt.Errorf("plan: %w", err)
	}
	if _, err := plan.DroppedPaths(ctx, fetch); err != nil {
		return nil, nil, fmt.Errorf("dropped paths: %w", err)
	}
	at := restoredAt{}
	out, places := map[string]modelVerdict{}, map[string]string{}
	for _, v := range plan.Prune {
		for _, f := range v.Files {
			if f.S3Key == "" {
				continue
			}
			p := at.of(v, f.Path)
			out[f.S3Key] = modelVerdict{dropped: !plan.keeps(v, p),
				folded: plan.keptFolded[recasedAt{version: v.UploadID, place: p}]}
			places[f.S3Key] = p
		}
	}
	return out, places, nil
}

// checkCompactedPrunes checks (d) of the prunes of m's versions from the
// split at s with the older part compacted into c: each keeping the newest
// n judges each entry of the compaction it prunes as one of the chain
// judges that entry, at the same place.
func (m *recaseModel) checkCompactedPrunes(s int, c *Manifest) string {
	list := append([]*Manifest{c}, m.versions[s:]...)
	for n := 1; n < len(list); n++ {
		want, wantAt, err := pruneVerdicts(m.versions, n)
		if err != nil {
			return err.Error()
		}
		got, gotAt, err := pruneVerdicts(list, n)
		if err != nil {
			return "over the compaction: " + err.Error()
		}
		for _, k := range slices.Sorted(maps.Keys(got)) {
			if w, ok := want[k]; ok && wantAt[k] == gotAt[k] && w != got[k] {
				return fmt.Sprintf("(d) keeping the newest %d over the compaction %s, a prune judges %s at %s %+v, and over the chain %+v",
					n, c.UploadID, k, gotAt[k], got[k], w)
			}
		}
	}
	return ""
}

// recaseModelUNC is the UNC root checkUNC moves the model's root to.
const recaseModelUNC = "//srv/share"

// checkUNC checks (f) of m: a chain whose versions record the model's root,
// or none, merges under a UNC root as it does under the POSIX one, hiding
// the same entries (#2728 review round 6).
func (m *recaseModel) checkUNC(st *recaseModelStats) string {
	toUNC := func(p string) string {
		if rest, ok := strings.CutPrefix(p, recaseModelRoot); ok {
			return recaseModelUNC + rest
		}
		return p
	}
	unc := make([]*Manifest, len(m.versions))
	for i, v := range m.versions {
		if v.SourcePath != "" && v.SourcePath != recaseModelRoot && v.SourcePath != recaseModelRoot+"/" {
			return ""
		}
		c := *v
		c.SourcePath = toUNC(v.SourcePath)
		c.Files, c.UnstoredFiles = slices.Clone(v.Files), slices.Clone(v.UnstoredFiles)
		for j := range c.Files {
			c.Files[j].Path = toUNC(c.Files[j].Path)
		}
		for j := range c.UnstoredFiles {
			c.UnstoredFiles[j].Path = toUNC(c.UnstoredFiles[j].Path)
		}
		c.DeletedPaths = nil
		for _, p := range v.DeletedPaths {
			c.DeletedPaths = append(c.DeletedPaths, toUNC(p))
		}
		unc[i] = &c
	}
	for a := range m.versions {
		posix, under := newestFirstOf(m.versions, a+1), newestFirstOf(unc, a+1)
		want, wantHid := modelHead(posix)
		got, gotHid := modelHead(under)
		for i := range want {
			want[i] = toUNC(want[i])
		}
		if !slices.Equal(got, want) || !maps.Equal(gotHid, wantHid) {
			return fmt.Sprintf("(f) as of %s under %s, the view holds %v and hides %v as renamed, and under %s %v and %v",
				posix[0].UploadID, recaseModelUNC, got, gotHid, recaseModelRoot, want, wantHid)
		}
		st.uncHides += len(gotHid)
	}
	return ""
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
		fmt.Fprintf(&b, "  %s root=%q folds=%s tracked=%v:", v.UploadID, v.SourcePath, folds, v.TrackDeletes)
		for _, f := range v.Files {
			s := "stored"
			if f.S3Key == "" {
				s = "unstored"
			}
			fmt.Fprintf(&b, " %s=%s(%s)", f.Path, f.Checksum, s)
		}
		for _, f := range v.UnstoredFiles {
			fmt.Fprintf(&b, " %s=%s(kept unstored)", f.Path, f.Checksum)
		}
		for _, p := range v.DeletedPaths {
			fmt.Fprintf(&b, " -%s", p)
		}
		b.WriteString("\n")
	}
	return b.String()
}
