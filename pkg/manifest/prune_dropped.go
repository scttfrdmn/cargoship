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
// entry or a tombstone, read as MergeChain reads them: newest version first
// (the kept versions, then the pruned), in slash form, an entry with no S3Key
// isn't one (#902), and a version's tombstone of a path it also stores
// decides nothing (#1004). A tombstone counts unless its version records that
// its sync doesn't track deletes: before v0.52.0 a sync recorded one only with
// --track-deletes (#555), so one that records nothing tracked them.
//
// #1842: each pruned copy of a path is judged by the newest mention along the
// versions that build on the one holding it, itself included: a tombstone on
// another fork, of a version that doesn't read that copy, says nothing of it.
// The newest mention across the whole dataset excused a copy, so a tombstone
// one fork wrote let a prune drop another fork's only copy of the file, with
// only the "Drop:" warning, depending on which fork was written last.
func (p *PrunePlan) UnrecordedDrops(dropped []string) []string {
	if len(dropped) == 0 {
		return nil
	}
	want := make(map[string]bool, len(dropped))
	for _, d := range dropped {
		want[filepath.ToSlash(d)] = true
	}
	order := slices.Concat(p.Keep, p.Prune)
	stores := make([]map[string]bool, len(order))
	tombs := make([]map[string]bool, len(order))
	for i, m := range order {
		stores[i], tombs[i] = map[string]bool{}, map[string]bool{}
		for j := range m.Files {
			if k := filepath.ToSlash(m.Files[j].Path); want[k] && m.Files[j].S3Key != "" {
				stores[i][k] = true
			}
		}
		for _, d := range m.DeletedPaths {
			if k := filepath.ToSlash(d); want[k] {
				tombs[i][k] = true
			}
		}
	}
	chains := chainsOf(order)
	// recorded reports whether the newest mention of k along the versions
	// that build on holder, a version that stores it, is a tombstone that
	// counts.
	recorded := func(k, holder string) bool {
		for i, m := range order {
			if !chains[i][holder] {
				continue
			}
			switch {
			case stores[i][k]: // its own tombstone of k decides nothing (#1004)
				return false
			case tombs[i][k]:
				return m.TrackDeletes == nil || *m.TrackDeletes
			}
		}
		return false
	}
	var out []string
	for _, d := range dropped {
		k := filepath.ToSlash(d)
		for i, m := range order[len(p.Keep):] {
			if stores[len(p.Keep)+i][k] && !recorded(k, m.UploadID) {
				out = append(out, d)
				break
			}
		}
	}
	return out
}

// chainsOf returns, for each of versions, the upload IDs of its chain among
// them: itself, its parent, and so on, as far as versions hold them.
func chainsOf(versions []*Manifest) []map[string]bool {
	byID := make(map[string]*Manifest, len(versions))
	for _, m := range versions {
		byID[m.UploadID] = m
	}
	out := make([]map[string]bool, len(versions))
	for i, m := range versions {
		chain := map[string]bool{}
		for v := m; v != nil && !chain[v.UploadID]; v = byID[v.PreviousManifestID] {
			chain[v.UploadID] = true
		}
		out[i] = chain
	}
	return out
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
