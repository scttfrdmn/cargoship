package manifest

import (
	"context"
	"fmt"
	"sort"
)

// DroppedPaths returns, sorted, the paths of the files a pruned version of p
// holds and no kept version does (#1757): the prune removes the last versions
// that hold them, so they leave the backup. A file a kept version deleted
// (`sync --track-deletes`) is one of them, and so is a file a full version
// left out. Each kept version's effective view is resolved with fetch, as
// PlanKeepLast resolves it. A pruned version's own entries are its newest,
// so the files its view holds are those of its own entries and of the
// versions before it, which are pruned too or kept.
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
			kept[eff.Files[i].Path] = true
		}
	}
	seen := map[string]bool{}
	var out []string
	for _, m := range p.Prune {
		for i := range m.Files {
			path := m.Files[i].Path
			if !kept[path] && !seen[path] {
				seen[path] = true
				out = append(out, path)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// KeepsDeletedFiles reports whether every version p keeps records that its
// sync doesn't track deletes (Manifest.TrackDeletes false, #1757). Such a
// dataset promises that a file deleted from the source stays in the backup,
// so a prune that drops a file contradicts it. A version that records true,
// or nothing (written before v0.52.0, or an upload that isn't a sync), makes
// no such promise.
func (p *PrunePlan) KeepsDeletedFiles() bool {
	for _, k := range p.Keep {
		if k.TrackDeletes == nil || *k.TrackDeletes {
			return false
		}
	}
	return len(p.Keep) > 0
}
