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
// root (RelativeToSource), so one recorded under two spellings of a root is
// one (#1803 review round 2): a ghostship agent before v0.52.0 recorded a
// root it was given relative ("./src", with its files under "src/"), and the
// full version its first changed cycle since uploads of "/abs/src" holds the
// same files under "/abs/src/". A file outside its version's root compares
// whole, as before.
func (p *PrunePlan) DroppedPaths(ctx context.Context, fetch ChainFetcher) ([]string, error) {
	if len(p.Prune) == 0 {
		return nil, nil
	}
	kept := map[string]bool{}
	for _, k := range p.Keep {
		eff, err := ResolveEffective(ctx, k, fetch)
		if err != nil {
			return nil, fmt.Errorf("resolve effective view of kept version %s: %w", k.UploadID, err)
		}
		for i := range eff.Files {
			if f := &eff.Files[i]; f.S3Key != "" {
				kept[restoredAt(eff, f.Path)] = true
			}
		}
	}
	seen := map[string]bool{}
	var out []string
	for _, m := range p.Prune {
		for i := range m.Files {
			f := &m.Files[i]
			k := restoredAt(m, f.Path)
			if f.S3Key == "" || kept[k] || seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, f.Path)
		}
	}
	sort.Strings(out)
	return out, nil
}

// restoredAt is path, a file of m, in slash form, as a restore of m writes it:
// relative to m's root when it is under it, and whole otherwise.
func restoredAt(m *Manifest, path string) string {
	return filepath.ToSlash(RelativeToSource(m.SourcePath, path))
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
// still reads the copy. A version that builds on nothing the dataset holds, a
// full version or one whose parent was deleted with --allow-dependents,
// continues the dataset from the versions numbered just below it (I3), so a
// tombstone after it still excuses an older copy, as it did before #1842, and
// a full version that leaves the path out still breaks the promise. The walk
// visits each version once per path, over an index of the versions that build
// on each (I1): a set of each version's whole chain took memory quadratic in
// the versions, 2.68 GB at 8,000.
func (p *PrunePlan) UnrecordedDrops(dropped []string) []string {
	if len(dropped) == 0 {
		return nil
	}
	order := slices.Concat(p.Keep, p.Prune)
	paths := make(map[string]int, len(dropped))
	for _, d := range dropped {
		if k := filepath.ToSlash(d); paths[k] == 0 {
			paths[k] = len(paths) + 1
		}
	}
	// mentions[j-1] are the versions that mention path j, with how.
	mentions := make([][]pathMention, len(paths))
	note := func(i int, k string, how uint8) {
		if j := paths[k]; j > 0 {
			ms := mentions[j-1]
			if n := len(ms); n > 0 && ms[n-1].version == i {
				ms[n-1].how |= how
				return
			}
			mentions[j-1] = append(ms, pathMention{version: i, how: how})
		}
	}
	for i, m := range order {
		for j := range m.Files {
			if m.Files[j].S3Key != "" {
				note(i, filepath.ToSlash(m.Files[j].Path), mentionStores)
			}
		}
		for _, d := range m.DeletedPaths {
			note(i, filepath.ToSlash(d), mentionDeletes)
		}
	}
	children, topo := descendantIndex(order)
	how := make([]uint8, len(order))
	state := make([]uint8, len(order))
	var out []string
	for _, d := range dropped {
		ms := mentions[paths[filepath.ToSlash(d)]-1]
		for _, mn := range ms {
			how[mn.version] = mn.how
		}
		branchStates(order, children, topo, how, state)
		for _, mn := range ms {
			if mn.version >= len(p.Keep) && mn.how&mentionStores != 0 && state[mn.version] != 0 {
				out = append(out, d)
				break
			}
		}
		for _, mn := range ms {
			how[mn.version] = 0
		}
	}
	return out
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
// hold it; one that builds on nothing versions hold, a full version or one
// whose parent is gone, builds on each version numbered just below it, the
// greatest VersionOrdinal below its own (#1890 review round 2). A version on
// a cycle of parents is left out of topo.
func descendantIndex(versions []*Manifest) (children [][]int, topo []int) {
	byID := make(map[string]int, len(versions))
	for i, m := range versions {
		byID[m.UploadID] = i
	}
	byOrdinal := make([]int, len(versions))
	for i := range byOrdinal {
		byOrdinal[i] = i
	}
	sort.SliceStable(byOrdinal, func(a, b int) bool {
		return versions[byOrdinal[a]].VersionOrdinal < versions[byOrdinal[b]].VersionOrdinal
	})
	children = make([][]int, len(versions))
	parents := make([]int, len(versions))
	for i, m := range versions {
		if p, ok := byID[m.PreviousManifestID]; ok && m.PreviousManifestID != "" && p != i {
			children[p] = append(children[p], i)
			parents[i]++
			continue
		}
		// The versions numbered just below m: the run of the greatest
		// ordinal below m's.
		end := sort.Search(len(byOrdinal), func(a int) bool {
			return versions[byOrdinal[a]].VersionOrdinal >= m.VersionOrdinal
		})
		for a := end - 1; a >= 0; a-- {
			c := byOrdinal[a]
			if versions[c].VersionOrdinal != versions[byOrdinal[end-1]].VersionOrdinal {
				break
			}
			children[c] = append(children[c], i)
			parents[i]++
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
