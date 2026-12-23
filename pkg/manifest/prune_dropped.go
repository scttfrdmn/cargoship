package manifest

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
)

// DroppedPaths returns, sorted, the paths of the files a pruned version of p
// holds and no kept version does (#1757): the prune removes the last versions
// that hold them, so they leave the backup. A file a version recorded deleted
// (`sync --track-deletes`) is one of them, and so is a file a full version
// left out. Each kept version's effective view is resolved with fetch, as
// PlanKeepLast resolves it. A pruned version's own entries are its newest,
// so the files its view holds are those of its own entries and of the
// versions before it, which are pruned too or kept.
//
// As in MergeChain, only stored entries count, and paths compare in slash
// form, so a Windows path recorded with either separator is one (#1004). An
// entry with no S3Key was never stored (#902): a kept one keeps no file, and
// a pruned one holds no copy for the prune to delete. A kept version that
// builds on nothing is its own effective view, unstored entries and all, so
// its unstored entry of a path hid that the prune deleted the path's only
// copy (#1757 review). A path is returned as the newest pruned version that
// holds it spells it.
//
// A file is compared by the path a restore writes it at, under its version's
// root (restoredAt), so one recorded under two spellings of a root is
// one (#1803 review round 2): a ghostship agent before v0.52.0 recorded a
// root it was given relative ("./src", with its files under "src/"), and the
// full version its first changed cycle since uploads of "/abs/src" holds the
// same files under "/abs/src/". A file outside its version's root compares
// whole, as before. The places the kept versions hold are recorded in p, for
// UnrecordedDrops. #2741: so is each pruned version's file a kept view holds,
// at the place its own version gives it (keptEntries): under
// --allow-mixed-roots a view places an older version's file outside its own
// root at its whole path.
//
// #2703: a pruned version's file is kept when MergeChain hid it in a kept
// version's view only because a newer version of that view's chain, whose
// source ignores case, renamed it only in case (recaseLedger, #2728 review
// round 4), and the view still holds the file's newest entry since, as
// renamed, changed or renamed again (round 3): it is the file under its
// newer name. #2728 review: that is the merge's own judgement (mergeChain),
// so the file's version must be in the kept version's chain, older than the
// one that renamed it. A kept view
// that merely holds the other name, on another fork, in a version kept
// beside the pruned one, or in a compaction or cached view whose one answer
// is its newest version's, holds another file: the pruned one is its only
// copy, and it is dropped and named.
func (p *PrunePlan) DroppedPaths(ctx context.Context, fetch ChainFetcher) ([]string, error) {
	if len(p.Prune) == 0 {
		return nil, nil
	}
	kept, at := map[string]bool{}, restoredAt{}
	p.keptFolded, p.keptEntries = map[recasedAt]bool{}, nil
	for _, k := range p.Keep {
		chain := []*Manifest{k} // as ResolveEffective resolves it
		if k.PreviousManifestID != "" {
			var err error
			if chain, err = ResolveChain(ctx, k, fetch); err != nil {
				return nil, fmt.Errorf("resolve effective view of kept version %s: %w", k.UploadID, err)
			}
		}
		p.keptView(chain, kept, at, nil)
	}
	p.keptAt = kept
	return p.droppedFrom(kept, at), nil
}

// keptView merges chain, a kept version's, into its view, as MergeChain
// does, and records in kept each place at which the view holds a stored
// entry, and in p.keptFolded each entry of the chain it hid only because a
// newer version renamed its file in case (#2703, mergeChain), when it holds
// the file's newest entry since. gone, when not nil, reports an entry whose
// object a delete removes, which keeps no file (DroppedPathsByEntries).
func (p *PrunePlan) keptView(chain []*Manifest, kept map[string]bool, at restoredAt, gone func(*Manifest, *FileEntry) bool) {
	type renamedTo struct{ entry, succ entryAt }
	var hidden []renamedTo
	eff := mergeChain(chain, func(depth, i int, succ entryAt) {
		hidden = append(hidden, renamedTo{entryAt{depth, i}, succ})
	}, false)
	held := map[heldEntry]bool{}
	for i := range eff.Files {
		if f := &eff.Files[i]; f.S3Key != "" && (gone == nil || !gone(eff, f)) {
			kept[at.of(eff, f.Path)] = true
			held[heldEntry{f.chainDepth, f.Path}] = true
		}
	}
	p.keptCopies(chain, eff, held, kept, at)
	// #2728 review round 3: the view must hold the file as renamed. A
	// newer version may have deleted it, and stored another whose name
	// differs from it only in case on a source that keeps case: the
	// pruned copy is then the only one.
	for _, h := range hidden {
		m := chain[h.entry.depth]
		succ := chain[h.succ.depth].Files[h.succ.i].Path
		if held[heldEntry{h.succ.depth, succ}] {
			if p.keptFolded == nil {
				p.keptFolded = map[recasedAt]bool{}
			}
			p.keptFolded[recasedAt{version: m.UploadID, place: at.of(m, m.Files[h.entry.i].Path)}] = true
		}
	}
}

// heldEntry is an entry a merged view holds, by the depth of its version in
// the chain and its path (keptView).
type heldEntry struct {
	depth int
	path  string
}

// keptCopies records in p.keptEntries each stored copy of a file that eff,
// the view of chain, holds (held), where a restore of its own version
// writes it, as a pruned version's file is placed (droppedFrom), when kept
// doesn't hold that place (#2741). Under --allow-mixed-roots the view places
// an older version's file outside its own root at its whole path, and the
// prune named the file it keeps as dropped, and refused a prune that drops
// nothing. #2741 review, 4: each version's copy, not only the one the view
// takes, the newest: with v1 and v2 at /a storing x.txt and v3 at /b kept
// alone, v1's copy was named dropped.
//
// #2741 review round 2: each file the view holds was placed for every
// version of the chain whose root holds it, whether or not the version
// stores it, so in a chain of one root a prune took placings and map keys
// in the versions times the files: 100 versions of a 5,000-file root, kept
// 10, took 30 times as long as before #2741, and twice the memory. When
// every version reads its paths as the view does, the view places each copy
// where its own version does, so kept holds it, and nothing is recorded.
// Otherwise each version's own stored entries are read once.
//
// #2741 review round 3: a copy is of a file the view holds when the view
// places it where it places that file (restoredAt), its root's case folded
// as its reading folds it. Copies were matched by their whole paths, and
// one outside its own version's root was skipped: a compaction at /b holds
// /a/x.txt at its whole path, and the view of a newer version at /a places
// it at x.txt, so the prune named the compaction's copy dropped. Below the
// root a place keeps its case: on a source that records keeping case, X.txt
// and x.txt are two files, and a prune drops the last copy of one the view
// doesn't hold.
//
// #2828: a copy is of a file the view holds, too, when the merge keys it as
// that file (mergeKeys), as the newest mention of the place replaces it.
// The merge reads two spellings of each Windows root as one root, whatever
// the newest version's root, and the view places the older one outside its
// own root at its whole path: with v1 at C:\Data\Sub and v2 at C:\data\sub
// storing x, and v3 at C:\other kept alone, the view holds v2's x, and v1's
// copy, which it replaces, was named dropped.
func (p *PrunePlan) keptCopies(chain []*Manifest, eff *Manifest, held map[heldEntry]bool, kept map[string]bool, at restoredAt) {
	if len(chain) < 2 || !slices.ContainsFunc(chain, func(m *Manifest) bool { return at.reading(m) != at.reading(eff) }) {
		return
	}
	// The places at which this view, not another kept one, holds a file,
	// and the merge's keys of the files it holds.
	key, _ := mergeKeys(chain)
	places, keys := make(map[string]bool, len(held)), make(map[string]bool, len(held))
	for h := range held {
		places[at.of(eff, h.path)] = true
		keys[key(h.depth, h.path)] = true
	}
	for d, m := range chain {
		rd := at.reading(m)
		for i := range m.Files {
			e := &m.Files[i]
			if e.S3Key == "" || !places[at.of(eff, e.Path)] && !keys[key(d, e.Path)] {
				continue
			}
			if own := rd.relative(e.Path); !kept[own] {
				if p.keptEntries == nil {
					p.keptEntries = map[recasedAt]bool{}
				}
				p.keptEntries[recasedAt{version: m.UploadID, place: own}] = true
			}
		}
	}
}

// recasedAt is a pruned version's file at a place (restoredAt) that a kept
// view holds renamed only in case (#2703, DroppedPaths).
type recasedAt struct{ version, place string }

// keeps reports whether a kept version holds the file pruned version m
// stores at place at (restoredAt): a kept view holds a file there, or
// (#2703) holds it renamed only in case, as DroppedPaths found it.
func (p *PrunePlan) keeps(m *Manifest, at string) bool {
	k := recasedAt{version: m.UploadID, place: at}
	return p.keptAt[at] || p.keptFolded[k] || p.keptEntries[k]
}

// droppedFrom returns, sorted, the paths of the stored entries of p's pruned
// versions at places kept doesn't hold, once each, nor holds renamed only in
// case (p.keptFolded, #2703).
func (p *PrunePlan) droppedFrom(kept map[string]bool, at restoredAt) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range p.Prune {
		for i := range m.Files {
			f := &m.Files[i]
			k := at.of(m, f.Path)
			if f.S3Key == "" || kept[k] || seen[k] || p.keeps(m, k) {
				continue
			}
			seen[k] = true
			out = append(out, f.Path)
		}
	}
	sort.Strings(out)
	// #1890 review round 3: one spelling dropped at two places, as under two
	// roots, is one path to name.
	return slices.Compact(out)
}

// DroppedPathsByEntries is DroppedPaths for a delete of the pruned versions
// (#1891 review round 2): fetch reads no pruned version, so a kept version
// whose chain passes through one doesn't resolve and holds no file a
// restore can read. It keeps none. DroppedPaths returns such a version's
// error, and, given the pruned versions, resolved the chain through them, so
// a delete with --allow-dependents named nothing it dropped. gone, when not
// nil, reports an entry whose object the delete removes, as a compacted
// version's entry that names a pruned version's object (#1022): it keeps no
// file either. The kept places are recorded in p, for UnrecordedDrops.
//
// It reads each kept version's own entries once. DroppedPaths merged each
// kept version's chain, so a delete, which keeps every other version of the
// dataset, took time and memory in the versions times the files: 14 s and
// 21 GiB allocated at 400 versions of a 20,000-file root. A kept view holds
// an entry of a version of its chain, the newest of its place, or none after
// a tombstone, and that version is kept too and resolves, and its own view
// holds its own entries. So the kept views hold the places the kept
// versions' own stored entries hold, each placed where a restore of its
// version writes it (restoredAt). A chain that reaches a version p doesn't
// keep, as one of another dataset recorded before #521, is merged as
// DroppedPaths merges it (keptView), a file renamed only in case in it kept
// as there (#2728 review round 8), since that version's own view isn't kept: a
// tombstone after it takes its entries out of the kept views. A view places
// an older version's entry under its own root, so under a chain of two roots
// (--allow-mixed-roots), an older file outside the newer root is at its
// whole path in the newer view and under its root in the older one. The own
// entries place it only there, which can name more files dropped, never
// fewer.
func (p *PrunePlan) DroppedPathsByEntries(ctx context.Context, fetch ChainFetcher, gone func(*Manifest, *FileEntry) bool) ([]string, error) {
	if len(p.Prune) == 0 {
		return nil, nil
	}
	keep := make(map[string]bool, len(p.Keep))
	for _, k := range p.Keep {
		keep[k.UploadID] = true
	}
	kept, at := map[string]bool{}, restoredAt{}
	// #2728 review round 8: a file is kept renamed only in case as in
	// DroppedPaths, by the merge of a chain that reaches a version p doesn't
	// keep (keptView). A kept version's own entries hide nothing.
	p.keptFolded, p.keptEntries = nil, nil
	for _, k := range p.Keep {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		chain, err := ResolveChain(ctx, k, fetch)
		if err != nil {
			continue // it holds no file a restore can read
		}
		if slices.ContainsFunc(chain, func(v *Manifest) bool { return !keep[v.UploadID] }) {
			p.keptView(chain, kept, at, gone)
			continue
		}
		for i := range k.Files {
			if f := &k.Files[i]; f.S3Key != "" && (gone == nil || !gone(k, f)) {
				kept[at.of(k, f.Path)] = true
			}
		}
	}
	p.keptAt = kept
	return p.droppedFrom(kept, at), nil
}

// restoredAt places each path of a version as a restore of the version
// writes it (pathReading.relative): in slash form, relative to the
// version's root when it is under it, and whole otherwise. It reads each
// version's paths once (readingOf).
//
// #1826 review round 2: it placed them as RelativeToSource does, which takes
// `\` for a separator only on Windows and folds no UNC root in slash form,
// as a Windows writer has recorded one since v0.45.0. With a root spelled two
// ways, the kept view, which keeps an older version's spelling of a file it
// keeps, and a pruned version placed one file at two places, so a prune named
// a replaced copy, or a kept file, as dropped.
type restoredAt map[*Manifest]pathReading

// of is where a restore of m writes path, a path m records.
func (r restoredAt) of(m *Manifest, path string) string {
	return r.reading(m).relative(path)
}

// reading is how m's paths are read (readingOf), kept in r.
func (r restoredAt) reading(m *Manifest) pathReading {
	rd, ok := r[m]
	if !ok {
		rd = readingOf(m.SourcePath, m.Files)
		r[m] = rd
	}
	return rd
}

// UnrecordedDrops returns, in order, those of dropped (from DroppedPaths) that
// no version of p recorded deleted (#1757 review). A path whose newest mention
// is a tombstone was deleted from the source while the syncs tracked deletes,
// so a prune that drops it keeps the promise of a later sync that doesn't
// track them; one a full version left out breaks it. A mention is a stored
// entry or a tombstone, read as MergeChain reads them: in slash form, an entry
// with no S3Key isn't one (#902), and a version's tombstone of a path it also
// stores decides nothing (#1004). A tombstone counts unless its version
// records that its sync doesn't track deletes: before v0.52.0 a sync recorded
// one only with --track-deletes (#555), so one that records nothing tracked
// them.
//
// #1842: each pruned copy of a path is judged by the versions that build on
// the one holding it: a tombstone on another fork, of a version that doesn't
// read that copy, says nothing of it. The newest mention across the whole
// dataset excused a copy, so a tombstone one fork wrote let a prune drop
// another fork's only copy of the file, with only the "Drop:" warning.
//
// #1890 review round 2: each branch below the copy is judged on its own
// (I2). A copy is excused only when, on every line of versions from it to a
// version nothing builds on, the newest mention after it is a tombstone that
// counts: at a fork, one branch's tombstone said nothing of the other's, which
// still reads the copy. A full version continues only a line it is known to
// replace (descendantIndex), so a tombstone after it still excuses an older
// copy on that line, and a full version that leaves the path out still breaks
// the promise. The walk visits each version once per path, over an index of
// the versions that build on each (I1): a set of each version's whole chain
// took memory quadratic in the versions, 2.68 GB at 8,000.
//
// #1890 review round 3 (P1): a mention is keyed by where a restore of its
// version writes the path (restoredAt), as DroppedPaths compares files, so a
// copy or a tombstone under another spelling of the root ("./src" and
// "/abs/src", #1803) is judged with the path DroppedPaths returns. A dropped
// path is judged at the place of each pruned version that stores it so, other
// than one a kept version holds (as DroppedPaths found them), since the prune
// drops no copy there, and is returned when any of them is unrecorded.
func (p *PrunePlan) UnrecordedDrops(dropped []string) []string {
	if len(dropped) == 0 {
		return nil
	}
	order := slices.Concat(p.Keep, p.Prune)
	spelled := make(map[string]bool, len(dropped))
	for _, d := range dropped {
		spelled[filepath.ToSlash(d)] = true
	}
	// places[d] are the places of dropped path d: where a restore of each
	// pruned version that stores it so writes it, other than a kept one.
	keys, where := make(map[string]int), restoredAt{}
	places := make(map[string][]int, len(dropped))
	place := func(k string) int {
		if j, ok := keys[k]; ok {
			return j
		}
		keys[k] = len(keys)
		return keys[k]
	}
	for _, m := range p.Prune {
		for j := range m.Files {
			f := &m.Files[j]
			d, at := filepath.ToSlash(f.Path), where.of(m, f.Path)
			if f.S3Key == "" || !spelled[d] || p.keeps(m, at) {
				continue
			}
			if k := place(at); !slices.Contains(places[d], k) {
				places[d] = append(places[d], k)
			}
		}
	}
	// mentions[k] are the versions that mention place k, with how.
	mentions := make([][]pathMention, len(keys))
	note := func(i int, k string, how uint8) {
		if j, ok := keys[k]; ok {
			ms := mentions[j]
			if n := len(ms); n > 0 && ms[n-1].version == i {
				ms[n-1].how |= how
				return
			}
			mentions[j] = append(ms, pathMention{version: i, how: how})
		}
	}
	for i, m := range order {
		for j := range m.Files {
			if f := &m.Files[j]; f.S3Key != "" {
				note(i, where.of(m, f.Path), mentionStores)
			}
		}
		for _, d := range m.DeletedPaths {
			note(i, where.of(m, d), mentionDeletes)
		}
	}
	children, topo := descendantIndex(order)
	how := make([]uint8, len(order))
	state := make([]uint8, len(order))
	judged := make(map[int]bool, len(keys)) // place k: unrecorded
	unrecorded := func(k int) bool {
		if u, ok := judged[k]; ok {
			return u
		}
		ms := mentions[k]
		for _, mn := range ms {
			how[mn.version] = mn.how
		}
		branchStates(order, children, topo, how, state)
		u := false
		for _, mn := range ms {
			if mn.version >= len(p.Keep) && mn.how&mentionStores != 0 && state[mn.version] != 0 {
				u = true
				break
			}
		}
		for _, mn := range ms {
			how[mn.version] = 0
		}
		judged[k] = u
		return u
	}
	var out []string
	for _, d := range dropped {
		if slices.ContainsFunc(places[filepath.ToSlash(d)], unrecorded) {
			out = append(out, d)
		}
	}
	return out
}

// A TypeChange is a file a prune drops whose place a kept version holds as
// the other type (#2299): a file at a directory above it, or files under it.
// The path changed between a directory and a file in the source, and the
// newer version's file hides the older version's entries there (#2195), so
// no kept version holds the file, and only the versions the prune removes do.
type TypeChange struct {
	Path string // the dropped file, as DroppedPaths names it
	// At is the place (restoredAt) of the dropped file, where a restore of
	// its version writes it under the version's root, and File the place of
	// a file a kept version holds there: the directory above At that became
	// a file when Under, and otherwise the least place under At, which
	// became a directory. The two are in one form, so a message names both
	// alike (#2299 review).
	At    string
	File  string
	Under bool
}

// TypeChanges returns, in order, those of dropped (from DroppedPaths or
// DroppedPathsByEntries) that a kept version can't hold because it holds
// their place as the other type (#2299), each with a kept file there. Nil
// before DroppedPaths runs.
//
// A dropped path is judged at each place a pruned version that stores it
// so puts it, other than a kept one, as UnrecordedDrops judges it, and is
// returned only when each of those places is one (#2299 review): the
// refusal names a path when any of its places is unrecorded, and a place
// that isn't a type change has another cause. A place counts only when its
// version's root is a kept version's root, as the root rule compares roots
// (chainRootsOf): places are under each version's own root, and under a
// chain of two roots d/x of one isn't under the file d of the other, whose
// root replaced it. Places compare exactly, so a change in case alone isn't
// one.
//
// Without it a prune of a dataset whose syncs don't track deletes was
// refused for such files with only the causes of a full version or a fork,
// which sent the user to the wrong place.
func (p *PrunePlan) TypeChanges(dropped []string) []TypeChange {
	if len(dropped) == 0 || len(p.keptAt) == 0 {
		return nil
	}
	spelled := make(map[string]bool, len(dropped))
	for _, d := range dropped {
		spelled[filepath.ToSlash(d)] = true
	}
	roots := chainRootsOf(slices.Concat(p.Keep, p.Prune))
	keptRoot := func(r rootOf) bool {
		return slices.ContainsFunc(roots[:len(p.Keep)], func(k rootOf) bool {
			return k.ok == r.ok && (!r.ok || r.same(k))
		})
	}
	below := keptBelow(p.keptAt)
	found, other, where := make(map[string]TypeChange), make(map[string]bool), restoredAt{}
	for i, m := range p.Prune {
		sameRoot := keptRoot(roots[len(p.Keep)+i])
		for j := range m.Files {
			f := &m.Files[j]
			d := filepath.ToSlash(f.Path)
			if f.S3Key == "" || !spelled[d] || other[d] {
				continue
			}
			at := where.of(m, f.Path)
			if p.keeps(m, at) {
				continue // the prune drops no copy there
			}
			c, ok := TypeChange{}, false
			if sameRoot {
				c, ok = p.typeChangeAt(at, below)
			}
			switch _, seen := found[d]; {
			case !ok:
				other[d] = true
				delete(found, d)
			case !seen:
				found[d] = c
			}
		}
	}
	var out []TypeChange
	for _, d := range dropped {
		if c, ok := found[filepath.ToSlash(d)]; ok {
			c.Path = d
			out = append(out, c)
		}
	}
	return out
}

// typeChangeAt returns the type change of a dropped file at place at, and
// whether there is one: a kept file at a directory above it, or the least
// kept place under it (below, from keptBelow).
func (p *PrunePlan) typeChangeAt(at string, below map[string]string) (TypeChange, bool) {
	for up := parentPlace(at); up != ""; up = parentPlace(up) {
		if p.keptAt[up] {
			return TypeChange{At: at, File: up, Under: true}, true
		}
	}
	if k, ok := below[at]; ok {
		return TypeChange{At: at, File: k}, true
	}
	return TypeChange{}, false
}

// keptBelow returns, for each directory place above a place of kept, the
// least place of kept under it.
func keptBelow(kept map[string]bool) map[string]string {
	below := make(map[string]string)
	for k := range kept {
		for d := parentPlace(k); d != ""; d = parentPlace(d) {
			if least, ok := below[d]; ok && least <= k {
				break // every place above d holds one no greater too
			}
			below[d] = k
		}
	}
	return below
}

// pathMention is how a version mentions a path: it stores it, records it
// deleted, or both.
type pathMention struct {
	version int
	how     uint8
}

const (
	mentionStores  uint8 = 1 << iota // a stored entry of the path
	mentionDeletes                   // a tombstone of it
)

const (
	branchUnrecorded  uint8 = 1 << iota // a branch's newest mention isn't a tombstone that counts
	branchUnmentioned                   // a branch mentions the path nowhere
)

// descendantIndex returns, for each of versions, the versions that build on
// it (children), and an order of the versions in which each comes before
// those that build on it (topo). A version builds on its parent when versions
// hold it. A version on a cycle of parents, one that names itself included,
// is left out of topo.
//
// #1890 review round 3: a version that builds on nothing continues a line of
// the dataset only when it is known which, so a tombstone after it excuses
// only the copies on that line:
//   - a full version that records the version it continues
//     (ReplacesManifestID, since v0.52.0) continues that one, when versions
//     hold it;
//   - one that records none, written before v0.52.0, continues the versions
//     numbered below it only when they form a single line (lineBelow), and
//     then its tip;
//   - one that records none but was written by a sync since v0.52.0, which
//     records whether it tracks deletes (TrackDeletes), continues nothing
//     (round 4): such a sync records the version it continues whenever that
//     is known, so none was, as for `sync --force` in a forked dataset or a
//     fleet cycle whose cache entry, at an older schema, named no version;
//   - one whose parent versions don't hold, deleted with `delete
//     --allow-dependents`, continues nothing: a version numbered below it may
//     be a sibling of its parent, and is never known to be an ancestor.
//
// Otherwise it starts a line of its own, and the tips of the versions below
// it are judged by their own branches, as #1842 judged them. Round 2 took
// the versions numbered just below it for its parents, so a full version an
// agent uploaded continued another agent's fork, and its tombstone excused
// that fork's only copy of a file.
func descendantIndex(versions []*Manifest) (children [][]int, topo []int) {
	byID := make(map[string]int, len(versions))
	for i, m := range versions {
		byID[m.UploadID] = i
	}
	children = make([][]int, len(versions))
	parents := make([]int, len(versions))
	link := func(p, c int) {
		children[p] = append(children[p], c)
		parents[c]++
	}
	tip := lineBelow(versions)
	for i, m := range versions {
		switch {
		case m.PreviousManifestID != "":
			if p, ok := byID[m.PreviousManifestID]; ok {
				link(p, i)
			}
		case m.ReplacesManifestID != "":
			if p, ok := byID[m.ReplacesManifestID]; ok {
				link(p, i)
			}
		case tip[i] >= 0 && m.TrackDeletes == nil:
			link(tip[i], i)
		}
	}
	topo = make([]int, 0, len(versions))
	for i, n := range parents {
		if n == 0 {
			topo = append(topo, i)
		}
	}
	for t := 0; t < len(topo); t++ {
		for _, c := range children[topo[t]] {
			if parents[c]--; parents[c] == 0 {
				topo = append(topo, c)
			}
		}
	}
	return children, topo
}

// lineBelow returns, for each of versions, the tip of the versions numbered
// below it when they form a single line, and -1 otherwise (#1890 review
// round 3). They form one when their VersionOrdinals are distinct and each
// but the lowest builds on the one numbered just below it: its parent, the
// version it records it continues, or, for a full version written before
// v0.52.0 that records neither, the tip of the line below it, which is that
// one. A fork, a tie of ordinals (two agents' versions, or a version written
// before #521 with none), a missing link, or a full version since v0.52.0
// that records none (round 4) anywhere below a version leaves it no line.
func lineBelow(versions []*Manifest) []int {
	byOrdinal := make([]int, len(versions))
	for i := range byOrdinal {
		byOrdinal[i] = i
	}
	sort.SliceStable(byOrdinal, func(a, b int) bool {
		return versions[byOrdinal[a]].VersionOrdinal < versions[byOrdinal[b]].VersionOrdinal
	})
	// line[a]: byOrdinal[:a+1] form a single line.
	line := make([]bool, len(byOrdinal))
	for a, i := range byOrdinal {
		if a == 0 {
			line[a] = true
			continue
		}
		prev, m := versions[byOrdinal[a-1]], versions[i]
		line[a] = line[a-1] && m.VersionOrdinal > prev.VersionOrdinal &&
			(m.PreviousManifestID == prev.UploadID ||
				m.PreviousManifestID == "" && (m.ReplacesManifestID == prev.UploadID ||
					m.ReplacesManifestID == "" && m.TrackDeletes == nil))
	}
	tip := make([]int, len(versions))
	for a, i := range byOrdinal {
		// below is the number of versions numbered below byOrdinal[a].
		below := sort.Search(a, func(b int) bool {
			return versions[byOrdinal[b]].VersionOrdinal >= versions[i].VersionOrdinal
		})
		tip[i] = -1
		if below > 0 && line[below-1] {
			tip[i] = byOrdinal[below-1]
		}
	}
	return tip
}

// branchStates sets state[i], for each version, to what the branches from
// it, itself included, say of a path each version mentions as how[i] says:
// whether one's newest mention isn't a tombstone that counts
// (branchUnrecorded), and whether one mentions it nowhere
// (branchUnmentioned). A version on a cycle of parents, which topo leaves
// out, is taken for unrecorded.
func branchStates(versions []*Manifest, children [][]int, topo []int, how, state []uint8) {
	for i := range state {
		state[i] = branchUnrecorded
	}
	for t := len(topo) - 1; t >= 0; t-- {
		i := topo[t]
		s := branchUnmentioned
		if len(children[i]) > 0 {
			s = 0
			for _, c := range children[i] {
				s |= state[c]
			}
		}
		if s&branchUnmentioned != 0 && how[i] != 0 {
			// i is the newest mention on the branches below it that
			// mention the path nowhere.
			s &^= branchUnmentioned
			if td := versions[i].TrackDeletes; how[i]&mentionStores != 0 || td != nil && !*td {
				s |= branchUnrecorded // its own tombstone of a path it stores decides nothing (#1004)
			}
		}
		state[i] = s
	}
}

// KeepsDeletedFiles reports whether every version p keeps records that its
// sync doesn't track deletes (Manifest.TrackDeletes false, #1757). Such a
// dataset promises that a file deleted from the source stays in the backup,
// so a prune that drops a file no version recorded deleted (UnrecordedDrops)
// breaks it. A version that records true, or nothing (written before
// v0.52.0, or an upload that isn't a sync), makes no such promise.
func (p *PrunePlan) KeepsDeletedFiles() bool {
	for _, k := range p.Keep {
		if k.TrackDeletes == nil || *k.TrackDeletes {
			return false
		}
	}
	return len(p.Keep) > 0
}
