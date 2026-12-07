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
// in the dataset is a tombstone was deleted from the source while the syncs
// tracked deletes, so a prune that drops it keeps the promise of a later sync
// that doesn't track them; one a full version left out breaks it. A mention is
// a stored entry or a tombstone, read as MergeChain reads them: newest version
// first (the kept versions, then the pruned), in slash form, an entry with no
// S3Key isn't one (#902), and a version's tombstone of a path it also stores
// decides nothing (#1004). A tombstone counts unless its version records that
// its sync doesn't track deletes: before v0.52.0 a sync recorded one only with
// --track-deletes (#555), so one that records nothing tracked them.
func (p *PrunePlan) UnrecordedDrops(dropped []string) []string {
	if len(dropped) == 0 {
		return nil
	}
	recorded := make(map[string]bool, len(dropped))
	for _, d := range dropped {
		recorded[filepath.ToSlash(d)] = false
	}
	decided := map[string]bool{}
	for _, m := range slices.Concat(p.Keep, p.Prune) {
		stores := map[string]bool{}
		for i := range m.Files {
			k := filepath.ToSlash(m.Files[i].Path)
			if _, ok := recorded[k]; ok && m.Files[i].S3Key != "" {
				stores[k] = true
			}
		}
		tracked := m.TrackDeletes == nil || *m.TrackDeletes
		for _, d := range m.DeletedPaths {
			k := filepath.ToSlash(d)
			if _, ok := recorded[k]; ok && !decided[k] && !stores[k] {
				decided[k] = true
				recorded[k] = tracked
			}
		}
		for k := range stores {
			decided[k] = true
		}
	}
	var out []string
	for _, d := range dropped {
		if !recorded[filepath.ToSlash(d)] {
			out = append(out, d)
		}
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
