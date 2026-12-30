package manifest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

// PrunePlan is a garbage-collection plan for one dataset (#521 phase 3): which
// versions to keep vs prune, which kept versions must be compacted into
// self-contained manifests first, and the object keys that must survive because
// a kept version's effective view still references them. It is computed purely
// — no S3 mutation — so the deletion decision can be proven correct (and
// previewed with --dry-run) before any object is removed.
type PrunePlan struct {
	Keep  []*Manifest // versions retained (newest-first)
	Prune []*Manifest // versions whose objects/manifest become deletion candidates (newest-first)
	// CompactIDs are the upload IDs of the kept versions whose parent is pruned,
	// newest-first. Each must be rewritten self-contained before any pruned
	// manifest is removed. A linear dataset has at most one; a forked one (two
	// versions sharing a parent) can have several (#1019).
	CompactIDs []string
	// StampIDs are the upload IDs of the kept versions, newest first, that
	// the prune doesn't compact and that continue a version it removes
	// (ContinuesID), and that a read by date counts from a later time than
	// they record (#3005): a full version a writer whose clock was behind
	// recorded counts from the version it replaced (#2886), and once that
	// one is gone, from its own time. Each is stored again recording
	// NotBefore[id] (Manifest.NotBefore) before any pruned manifest is
	// removed.
	StampIDs []string
	// NotBefore is, for each of CompactIDs and StampIDs, the time a read by
	// date counts it from before the prune (EffectiveTimes, over every
	// version), which its compaction (CompactionRecord.NewestCreatedAt) or
	// its stamp (Manifest.NotBefore) records, so that removing the versions
	// it continues doesn't date it earlier (#3005).
	NotBefore      map[string]time.Time
	KeepObjectKeys map[string]bool // object keys (resolved, #906) a kept version's effective view references — MUST NOT be deleted
	// keptAt are the places (restoredAt) where a kept version's effective
	// view holds a stored file, as DroppedPaths last found them, so that
	// UnrecordedDrops judges only the copies the prune drops (#1890 review
	// round 3). Nil until DroppedPaths runs.
	keptAt map[string]bool
	// keptFolded are the pruned versions' files a kept view holds renamed
	// only in case, as MergeChain hid them in a kept version's chain
	// (DroppedPaths, #2703, #2728 review), so a prune keeps them (keeps).
	keptFolded map[recasedAt]bool
	// keptEntries are the pruned versions' files a kept view holds, each
	// placed where a restore of its own version writes it (DroppedPaths,
	// #2741), so a prune keeps them (keeps): under --allow-mixed-roots a
	// view places an older version's file outside its own root at its whole
	// path, where a restore of the older version writes it under that root.
	// A view whose versions all place their files as it does records none
	// (keptCopies): keptAt holds them.
	keptEntries map[recasedAt]bool
	// keptBy is, for each of KeepObjectKeys, the kept versions whose
	// effective view references it (KeptBy).
	keptBy map[string][]string
}

// KeptBy returns the upload IDs of the kept versions whose effective view
// references key, one of KeepObjectKeys, in the plan's order, or nil when
// none does. A prune names them as what keeps an object it doesn't delete
// (#2854 review, round 2).
func (p *PrunePlan) KeptBy(key string) []string {
	return p.keptBy[key]
}

// mixedChainIssue tracks pruning a dataset that mixes direct and chunked
// versions (#1269).
const mixedChainIssue = "https://github.com/scttfrdmn/cargoship/issues/1269"

// mixedChainError is prune's refusal of a chain whose versions a and b were
// stored in different modes (#1251). It used to blame "the direct fast path for
// a small delta" and call the limitation "tracked for a follow-up". The mode is
// chosen from the whole source tree (startStages estimates the root and ignores
// IncludeOnlyFiles), and nothing tracked it.
//
// #1845 review: since v0.52.0 an incremental keeps its dataset's mode, so the
// tree chooses only a full version's, and the message says what still mixes
// an incremental. It names no --encrypt-manifest cause: prune refuses a
// dataset with an encrypted-manifest version before it judges the chain.
func mixedChainError(a, b *Manifest) error {
	mode := func(m *Manifest) string {
		switch {
		case deletionOnly(m):
			return "deletion-only"
		case len(m.Chunks) == 0:
			return "direct"
		}
		return "chunked"
	}
	return fmt.Errorf("the chain mixes direct-upload and chunked versions (version %d (upload %s) is %s, "+
		"version %d (upload %s) is %s), which prune can't compact yet; refusing to prune. A full version's mode "+
		"is chosen from the whole source tree, so a chain mixes when the tree crosses a direct-mode threshold "+
		"(1,000 files, 500 MB in total, or a 5 MB average file size) between full versions, or when a full "+
		"version was uploaded with a flag that only shapes chunks (--shard-count, --shard-strategy, a "+
		"--compression-level other than 0, --enable-dedup or --frame-size), which packs a small tree into "+
		"chunks: in upload since v0.51.0, and in sync or ghostship run since v0.52.0. Since v0.52.0 an "+
		"incremental of upload, sync or ghostship run keeps its dataset's mode (before, each version chose "+
		"from the whole tree, not from its delta), unless a file over 5 GiB, which no single object holds, "+
		"packs it into chunks, or upload's --direct-upload, --force-direct-upload, --direct-upload=false or "+
		"--direct-upload-threshold-mb 0 chooses its mode outright. Every version is still fully restorable. "+
		"Pruning a mixed chain is tracked in %s",
		a.VersionOrdinal, a.UploadID, mode(a), b.VersionOrdinal, b.UploadID, mode(b), mixedChainIssue)
}

// mixedCompactionError is prune's refusal to compact kept version k, whose
// chain back to its full version, full, mixes modes (#1817). Only that chain
// is merged, so the refusal names k and full, and the --keep-last values that
// plan a prune (keepLastThatPlans): keep, the one that keeps full, and fewer,
// the largest below the one asked for, each 0 when it doesn't plan one. A
// kept range that starts at a full version compacts nothing of its branch.
//
// #2792 review round 3: each value is judged with the pinned versions, those
// a compaction's backup builds on, that the prune found for its own
// --keep-last, n. A prune at another value reads the backups again, and a
// backup it prunes, or one only its kept versions lead to, can pin other
// versions, so the refusal says that such a prune may keep others, or
// refuse.
func mixedCompactionError(k, full *Manifest, keep, fewer, pinned, n int, mixed error) error {
	var ways []string
	if keep > 0 {
		ways = append(ways, fmt.Sprintf("--keep-last %d keeps version %d, so the range kept starts at a full version", keep,
			full.VersionOrdinal))
	}
	if fewer > 0 {
		ways = append(ways, fmt.Sprintf("--keep-last %d keeps fewer versions, and compacts none whose chain mixes modes", fewer))
	}
	ways = append(ways, "upload a full version (sync --force) and prune to it")
	pins := ""
	if pinned > 0 && (keep > 0 || fewer > 0) {
		pins = fmt.Sprintf(". Each --keep-last named keeps the %d version(s) that a compaction's backup builds on, "+
			"as this prune found them for --keep-last %d: a prune at that value reads the backups again, so it may "+
			"keep other versions, or refuse", pinned, n)
	}
	return fmt.Errorf("prune would compact version %d (upload %s), the oldest version it keeps of its branch, "+
		"with the versions it builds on back to its full version %d (upload %s): %w. Deleting whole versions "+
		"needs no compaction, whatever their mode: %s%s",
		k.VersionOrdinal, k.UploadID, full.VersionOrdinal, full.UploadID, mixed, strings.Join(ways, "; or "), pins)
}

// mixedModes returns the first two versions of chain (newest first, as
// ResolveChain returns it), counted from its full version, that were stored
// in different modes, or nil, nil when it has one mode. A deletion-only
// version stores neither, so it mixes nothing (#1452).
func mixedModes(chain []*Manifest) (a, b *Manifest) {
	for i := len(chain) - 1; i >= 0; i-- {
		m := chain[i]
		switch {
		case deletionOnly(m):
		case a == nil:
			a = m
		case (len(m.Chunks) == 0) != (len(a.Chunks) == 0):
			return a, m
		}
	}
	return nil, nil
}

// PlanKeepLast computes a keep-last-N prune plan for the dataset `members` (all
// versions, any order). It keeps the newest n by version ordinal (HEAD always
// kept) and prunes the rest. Every kept version whose parent is pruned still
// walks the pruned ancestors, so it is marked for compaction (rewrite as a
// self-contained manifest); after that the pruned manifests are removable. In a
// linear dataset that is only the oldest kept version, but a dataset forks when
// two versions share a parent (overlapping syncs, or two agents under one
// writer id), and then every branch's oldest kept version needs it: compacting
// only the oldest overall left the HEAD chained to a deleted manifest (#1019).
// KeepObjectKeys is the union of every kept
// version's effective object keys (resolved via fetch) so an object that a
// pruned version also lists is still protected when a kept version needs it.
//
// It errors if n < 1, or if a version it must compact builds on versions back
// to its full version that mix direct and chunked uploads: compaction merges
// that chain with MergeChain, which assumes a single mode. Versions of
// different modes elsewhere in the dataset are no reason to refuse (#1817):
// deleting a whole version merges nothing, and a kept version that isn't
// compacted keeps its chain as it is. When n >= len(members) nothing is
// pruned.
//
// The versions alsoKeep names, by upload ID, are kept too, wherever they
// rank (#1858 review round 3): prune keeps those that the backup of a
// compaction that may still be undone builds on. They are kept as they are,
// never compacted, and a version of the newest n that builds on one needs
// no compaction when its chain is kept (#2707): prune pins a backup's whole
// chain (backupChains). One that builds on a version the plan prunes is
// counted with the pruned versions (keepLastSplit), as every version past
// the newest n was before, so a version that builds on it is compacted.
func PlanKeepLast(ctx context.Context, members []*Manifest, n int, fetch ChainFetcher, alsoKeep ...string) (*PrunePlan, error) {
	if n < 1 {
		return nil, fmt.Errorf("keep-last must be >= 1")
	}
	if len(members) == 0 {
		return nil, fmt.Errorf("no versions found for this dataset")
	}

	sorted := newestFirst(members)

	plan := &PrunePlan{KeepObjectKeys: map[string]bool{}}
	if n >= len(sorted) {
		plan.Keep = sorted
		return plan, nil // nothing to prune
	}
	var cut []*Manifest
	plan.Keep, plan.Prune, cut = keepLastSplit(sorted, n, alsoKeep)

	// A kept version whose parent is pruned chains through pruned ancestors →
	// compact it so it no longer depends on a pruned manifest. A kept version
	// whose parent is kept needs nothing: its chain reaches a compacted or root
	// version before it reaches a pruned one. #2707: a version alsoKeep pins is
	// kept, so the one that builds on it needs nothing either, unless the
	// pinned one builds on a pruned version (cut).
	compact, mixed, err := compactions(ctx, sorted[:n], cut, fetch)
	if err != nil {
		return nil, err
	}
	if mixed != nil {
		fewer := 0
		for m := n - 1; m >= 1 && fewer == 0; m-- {
			if keepLastThatPlans(ctx, sorted, m, fetch, alsoKeep) {
				fewer = m
			}
		}
		keep := keepThrough(sorted, mixed.full)
		if !keepLastThatPlans(ctx, sorted, keep, fetch, alsoKeep) {
			keep = 0
		}
		return nil, mixedCompactionError(mixed.k, mixed.full, keep, fewer, len(plan.Keep)-n, n,
			mixedChainError(mixed.a, mixed.b))
	}
	plan.CompactIDs = compact
	plan.StampIDs, plan.NotBefore = datedKept(members, plan.Keep, plan.Prune, compact)

	// Protect every object a kept version's effective view references, at
	// every key it may be stored at: restore reads it from the first of them
	// that holds it (ObjectKeys.Alternates, #1637). The view of a version
	// that isn't compacted may mix direct and chunked versions (#1817), so
	// every key it names counts: its chunks', and each file's own.
	for _, k := range plan.Keep {
		eff, err := ResolveEffective(ctx, k, fetch)
		if err != nil {
			return nil, fmt.Errorf("resolve effective view of kept version %s: %w", k.UploadID, err)
		}
		keys := NewObjectKeys(eff, eff.Prefix)
		keep := func(key string) {
			plan.KeepObjectKeys[key] = true
			if plan.keptBy == nil {
				plan.keptBy = map[string][]string{}
			}
			if !slices.Contains(plan.keptBy[key], k.UploadID) {
				plan.keptBy[key] = append(plan.keptBy[key], k.UploadID)
			}
		}
		for _, key := range OwnObjectKeys(eff, eff.Prefix) {
			keep(key)
			for _, alt := range keys.Alternates(key) {
				keep(alt)
			}
		}
	}
	return plan, nil
}

// KeepLastOf returns the --keep-last of members, the versions of a dataset,
// whose PlanKeepLast prunes target alone, or 0 when no plan does (#1891
// review round 2). That needs target to be the oldest, each other version's
// chain to resolve on fetch, and each chain it compacts to have one mode, as
// PlanKeepLast checks them. PlanKeepLast also resolves each kept version's
// view, to protect the objects it names, so a delete that asked it for the
// --keep-last to name merged every other version's chain; this resolves
// their chains only, which is all its plan can fail on.
//
// alsoKeep is the versions a prune keeps for a compaction's backup, as
// PlanKeepLast takes them. #2802: a prune keeps target when one pins it,
// so no --keep-last prunes it, and the delete that asked named one.
func KeepLastOf(ctx context.Context, members []*Manifest, target *Manifest, fetch ChainFetcher, alsoKeep ...string) int {
	n := len(members) - 1
	if n < 1 || target == nil || slices.Contains(alsoKeep, target.UploadID) {
		return 0
	}
	sorted := newestFirst(members)
	if sorted[n] != target {
		return 0
	}
	if _, mixed, err := compactions(ctx, sorted[:n], sorted[n:], fetch); err != nil || mixed != nil {
		return 0
	}
	for _, k := range sorted[:n] {
		if _, err := ResolveChain(ctx, k, fetch); err != nil {
			return 0
		}
	}
	return n
}

// KeptByKeepLast returns the versions of members, a dataset's, that a
// --keep-last n keeps before any version is kept for a compaction's backup,
// newest first, and the others, as PlanKeepLast counts them. #2802: a
// prune reads the backups those versions lead to before it plans, and
// plans once, with the versions they pin. It planned first without them,
// and a refusal of that plan, as of a compaction a pin would have made
// needless, stopped the prune before the pins were read.
func KeptByKeepLast(members []*Manifest, n int) (kept, rest []*Manifest) {
	sorted := newestFirst(members)
	n = min(max(n, 0), len(sorted))
	return sorted[:n], sorted[n:]
}

// newestFirst returns members sorted as --keep-last counts them: the highest
// VersionOrdinal first, and of one ordinal, the latest CreatedAt.
func newestFirst(members []*Manifest) []*Manifest {
	sorted := append([]*Manifest(nil), members...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].VersionOrdinal != sorted[j].VersionOrdinal {
			return sorted[i].VersionOrdinal > sorted[j].VersionOrdinal
		}
		return sorted[i].CreatedAt.After(sorted[j].CreatedAt)
	})
	return sorted
}

// keepLastSplit returns the versions of sorted (newest first) that a
// --keep-last n which also keeps alsoKeep keeps and prunes (PlanKeepLast),
// and cut, those that a version of the newest n can't build on without
// being compacted (compactions): the pruned versions, and each pinned
// version that builds on one of cut. n is below len(sorted).
//
// #2707: a pinned version is kept as it is, so a version of the newest n
// that builds on it needs no compaction when the pinned version's chain is
// kept. Prune pins a backup's whole chain (backupChains), so each pinned
// version builds on a version it keeps, or on none, and cut is the pruned
// versions. #2792 review round 2: one that builds on a pruned version was
// refused, which stopped a prune that went ahead before. It is cut now, as
// every version past the newest n was before #2707: a version of the newest
// n that builds on it is compacted, not left chained through it to a
// manifest the prune deletes, and the pinned version is kept as it is, as
// before.
func keepLastSplit(sorted []*Manifest, n int, alsoKeep []string) (keep, prune, cut []*Manifest) {
	for i, m := range sorted {
		if i < n || slices.Contains(alsoKeep, m.UploadID) {
			keep = append(keep, m)
		} else {
			prune = append(prune, m)
		}
	}
	cut = slices.Clip(prune)
	gone := make(map[string]bool, len(prune))
	for _, m := range prune {
		gone[m.UploadID] = true
	}
	// Until no pinned version is added: one may build on another.
	for added := true; added; {
		added = false
		for _, k := range keep[n:] {
			if !gone[k.UploadID] && gone[k.PreviousManifestID] {
				gone[k.UploadID], added = true, true
				cut = append(cut, k)
			}
		}
	}
	return keep, prune, cut
}

// keepLastThatPlans reports whether a --keep-last m of sorted (newest first)
// is one prune's refusal may name: it prunes something (#1831), and every
// chain it compacts resolves and has one mode (#1890 review round 2). The
// --keep-last that keeps a mixed chain's full version can compact another
// branch's mixed chain, so it was named and refused in turn, and a smaller
// value whose chains couldn't be resolved made the refusal that error.
//
// #2792 review round 1: m keeps alsoKeep too, and prunes what PlanKeepLast
// prunes (keepLastSplit). It took every version past m for pruned, the
// pinned ones too, so a value whose HEAD builds on a pinned version was
// judged to compact the HEAD's chain, and when that chain mixed modes the
// refusal named no smaller --keep-last, though one would plan.
func keepLastThatPlans(ctx context.Context, sorted []*Manifest, m int, fetch ChainFetcher, alsoKeep []string) bool {
	if m < 1 || m >= len(sorted) {
		return false
	}
	_, prune, cut := keepLastSplit(sorted, m, alsoKeep)
	if len(prune) == 0 {
		return false
	}
	_, mixed, err := compactions(ctx, sorted[:m], cut, fetch)
	return err == nil && mixed == nil
}

// keepThrough returns the --keep-last that keeps v: its place in sorted,
// newest first, counted from 1.
func keepThrough(sorted []*Manifest, v *Manifest) int {
	for i, m := range sorted {
		if m.UploadID == v.UploadID {
			return i + 1
		}
	}
	return len(sorted)
}

// mixedCompaction is a kept version, k, that a prune would compact with the
// versions back to its full version, full, of which a and b were stored in
// different modes (mixedModes).
type mixedCompaction struct {
	k, full, a, b *Manifest
}

// compactions returns the versions of kept, the newest a prune keeps (newest
// first), that a prune that prunes prune compacts: each whose parent it
// prunes, which chains through pruned ancestors. The first of them whose
// chain back to its full version mixes modes (#1817), which compaction can't
// merge, is returned as mixed. A kept version whose parent is kept needs
// nothing: its chain reaches a compacted or root version before it reaches a
// pruned one. #2707: the pruned versions are prune, not every version past
// kept, which PlanKeepLast may keep too (alsoKeep): a version that builds on
// one was compacted for nothing.
func compactions(ctx context.Context, kept, prune []*Manifest, fetch ChainFetcher) ([]string, *mixedCompaction, error) {
	pruned := make(map[string]bool, len(prune))
	for _, m := range prune {
		pruned[m.UploadID] = true
	}
	var ids []string
	for _, k := range kept {
		if k.PreviousManifestID == "" || !pruned[k.PreviousManifestID] {
			continue
		}
		ids = append(ids, k.UploadID)
		chain, err := ResolveChain(ctx, k, fetch)
		if err != nil {
			return nil, nil, fmt.Errorf("resolve chain of kept version %s: %w", k.UploadID, err)
		}
		if a, b := mixedModes(chain); a != nil {
			return ids, &mixedCompaction{k: k, full: chain[len(chain)-1], a: a, b: b}, nil
		}
	}
	return ids, nil, nil
}

// ContinuesID is the upload ID of the version m continues: its parent
// (PreviousManifestID), or, for a full version or a compaction, which builds
// on nothing, the version it records it replaced (ReplacesManifestID, #2886),
// or "" when it records neither.
func ContinuesID(m *Manifest) string {
	if m.PreviousManifestID != "" {
		return m.PreviousManifestID
	}
	return m.ReplacesManifestID
}

// LineTime returns the time a read by date counts m from, as EffectiveTimes
// counts it over the versions stored (#3053): the newest NewestCreatedAt of
// m and of each version it continues (ContinuesID), read with fetch, back to
// the first that isn't stored. A writer that stores a full version in place
// of m records it on the full version (Builder.SetNotBefore). When fetch
// fails for a version for any other reason, LineTime returns the time of
// the versions read before it, a lower bound, and the error.
func LineTime(ctx context.Context, m *Manifest, fetch ChainFetcher) (time.Time, error) {
	at := m.NewestCreatedAt()
	seen := map[string]bool{m.UploadID: true}
	for id := ContinuesID(m); id != "" && !seen[id]; id = ContinuesID(m) {
		seen[id] = true
		next, err := fetch(ctx, id)
		switch {
		case err != nil && !errors.As(err, new(*RootedReadRefusedError)) && IsNotFound(err):
			// Not stored: a read counts nothing from it either. A refused
			// read where a release before v0.44.0 stored it unwraps to the
			// not-found of the current location, though it may be stored
			// there (the #3089 review, round 4).
			return at, nil
		case err != nil:
			return at, fmt.Errorf("read upload %s, a version upload %s continues: %w", id, m.UploadID, err)
		}
		if t := next.NewestCreatedAt(); t.After(at) {
			at = t
		}
		m = next
	}
	return at, nil
}

// EffectiveTimes returns the time a read by date (dataset --as-of) counts
// each of members, the versions of a dataset, from (#1640): the newest time
// it records a change of (NewestCreatedAt) and that of each version it
// continues (ContinuesID), back to the first that members don't hold. A
// writer's clock that stepped back records a version before the one it
// builds on, or replaces (#2886), and by its own CreatedAt a date before
// that version took it. The function is memoized, linear in the number of
// members, and cuts a cycle of malformed links. It takes only members.
func EffectiveTimes(members []*Manifest) func(*Manifest) time.Time {
	byID := make(map[string]*Manifest, len(members))
	for _, m := range members {
		byID[m.UploadID] = m
	}
	memo := make(map[*Manifest]time.Time, len(members))
	busy := map[*Manifest]bool{}
	var effective func(m *Manifest) time.Time
	effective = func(m *Manifest) time.Time {
		if at, ok := memo[m]; ok {
			return at
		}
		at := m.NewestCreatedAt()
		if busy[m] {
			return at
		}
		busy[m] = true
		defer delete(busy, m)
		if p := byID[ContinuesID(m)]; p != nil {
			if pat := effective(p); pat.After(at) {
				at = pat
			}
		}
		memo[m] = at
		return at
	}
	return effective
}

// datedKept returns the versions of keep that a prune of members which
// removes prune and compacts compact must stamp (PrunePlan.StampIDs), and
// the time each of them, and of compact, counts from (PrunePlan.NotBefore),
// as EffectiveTimes counts it over members, before the prune (#3005).
//
// A kept version counts from the versions it continues as long as they are
// kept. A compacted one records the time in its compaction. One the prune
// doesn't compact, whose version it continues the prune removes, is stamped
// when that time is later than the one it records: a full version that
// records the version it replaced, and a version kept for a compaction's
// backup whose parent is pruned (keepLastSplit). Every other kept version
// continues a kept version that counts from the time it did, so it does too.
func datedKept(members, keep, prune []*Manifest, compact []string) ([]string, map[string]time.Time) {
	effective := EffectiveTimes(members)
	pruned := make(map[string]bool, len(prune))
	for _, m := range prune {
		pruned[m.UploadID] = true
	}
	var stamps []string
	at := map[string]time.Time{}
	for _, k := range keep {
		switch t := effective(k); {
		case slices.Contains(compact, k.UploadID):
			at[k.UploadID] = t
		case pruned[ContinuesID(k)] && t.After(k.NewestCreatedAt()):
			stamps = append(stamps, k.UploadID)
			at[k.UploadID] = t
		}
	}
	return stamps, at
}

// KeepLastKeeping returns the --keep-last of members, the versions of a
// dataset, that keeps the version of upload id too, or 0 when members don't
// hold it: its place among them as --keep-last counts them, from 1. A prune
// that can't stamp a version names it, to keep the version that one
// continues (#3005).
func KeepLastKeeping(members []*Manifest, id string) int {
	for i, m := range newestFirst(members) {
		if m.UploadID == id {
			return i + 1
		}
	}
	return 0
}

// deletionOnly reports whether m stores nothing: no files and no chunks, only
// the deletions it records (#1452).
func deletionOnly(m *Manifest) bool {
	return len(m.Files) == 0 && len(m.Chunks) == 0
}

// PrunableObjectKeys returns the object keys (resolved against each manifest's
// prefix, #906) of the pruned versions' own data objects that no kept version
// references — i.e. the objects safe to delete.
func (p *PrunePlan) PrunableObjectKeys() []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range p.Prune {
		for _, key := range objectKeysOf(m) {
			if key != "" && !p.KeepObjectKeys[key] && !seen[key] {
				seen[key] = true
				out = append(out, key)
			}
		}
	}
	sort.Strings(out)
	return out
}

// PrunablePriorKeys maps the PriorObjectKey of each of PrunableObjectKeys
// (ObjectKeys) to the object's other keys, that key and its LegacySlashedKey,
// leaving out any a kept version may read (KeepObjectKeys). A writer before
// #1637 may have stored the object there, where restore also reads it, so a
// prune deletes it there too, but only when the object is at none of its
// other keys: then the object at the prior key is another one, such as the
// same upload's copy at the bucket root. Each direct file's key in the prefix
// as path.Join cleaned it (ObjectKeys.InCleanedPrefix) maps to no other key,
// and so does each of PrunableCleanedCopies (#2126).
func (p *PrunePlan) PrunablePriorKeys() map[string][]string {
	out := map[string][]string{}
	for _, m := range p.Prune {
		keys := NewObjectKeys(m, m.Prefix)
		for _, key := range objectKeysOf(m) {
			if key == "" || p.KeepObjectKeys[key] {
				continue
			}
			// #2088 review, H1: a direct file's key in the prefix as path.Join
			// cleaned it is in another dataset's uploads/ tree, and has no
			// other key. Its object is deleted only when no upload is stored
			// in its root, as one at a prior key.
			if keys.InCleanedPrefix(key) {
				out[key] = nil
				continue
			}
			prior, ok := keys.PriorObjectKey(key)
			if !ok || p.KeepObjectKeys[prior] {
				continue
			}
			others := []string{key}
			if legacy, ok := LegacySlashedKey(m.Prefix, key); ok {
				others = append(others, legacy)
			}
			out[prior] = others
		}
	}
	for c := range p.PrunableCleanedCopies() {
		out[c] = nil
	}
	return out
}

// PrunableOwnObjectKeys returns each of PrunableObjectKeys that is a direct
// file's key in the prefix as path.Join cleaned it shaped like an upload's
// own object, a chunk's or a manifest's (ObjectKeys.OwnObjectInCleanedPrefix,
// #2088 review R2). A prune keeps it, whatever its root holds: it may be the
// object of an upload stored there that has no manifest yet (#1691). So it
// keeps each of PrunableCleanedCopies in an upload root below its version's
// there (#2125 review B1′).
func (p *PrunePlan) PrunableOwnObjectKeys() map[string]bool {
	out := map[string]bool{}
	for _, m := range p.Prune {
		keys := NewObjectKeys(m, m.Prefix)
		for _, key := range objectKeysOf(m) {
			if key != "" && !p.KeepObjectKeys[key] && keys.OwnObjectInCleanedPrefix(key) {
				out[key] = true
			}
		}
	}
	for c, nested := range p.PrunableCleanedCopies() {
		if nested {
			out[c] = true
		}
	}
	return out
}

// PrunableCleanedCopies maps the CleanedCopyKey of each direct file of a
// pruned version that PrunableObjectKeys holds, where a direct upload before
// #2052 stored a copy of it that a resume kept (#2126), to whether that key
// is in an upload root below its version's there. A prune deletes the copy
// with the file, as one at a prior key, when no upload's manifest is stored
// in a root it is in, and keeps a nested one. It takes no copy of a file a
// kept version references: a store can hold the two keys as one object, so
// deleting the copy could delete the file the kept version reads. Nor one a
// kept version references itself.
func (p *PrunePlan) PrunableCleanedCopies() map[string]bool {
	out := map[string]bool{}
	for _, m := range p.Prune {
		if len(m.Chunks) > 0 {
			continue
		}
		for _, key := range objectKeysOf(m) {
			if key == "" || p.KeepObjectKeys[key] {
				continue
			}
			if c, nested, ok := CleanedCopyKey(m.Prefix, key); ok && !p.KeepObjectKeys[c] {
				out[c] = nested
			}
		}
	}
	return out
}

// objectKeysOf returns the object keys of the data objects a manifest lists:
// chunk keys for a chunked upload, or per-file keys for a direct upload (no
// chunks). On a delta manifest these are the version's OWN objects; on an
// effective (merged) manifest they are the full set the version references.
func objectKeysOf(m *Manifest) []string {
	// #906: keys are resolved against the manifest's prefix, as restore resolves
	// them. Using the stored, prefix-relative keys as object keys made prune miss
	// every object of a dataset under a prefix, and could delete an unrelated
	// object at the bucket root with the same key.
	at := NewObjectKeys(m, m.Prefix)
	if len(m.Chunks) == 0 {
		keys := make([]string, 0, len(m.Files))
		for i := range m.Files {
			if m.Files[i].S3Key != "" {
				keys = append(keys, at.Key(m.Files[i].S3Key))
			}
		}
		return keys
	}
	keys := make([]string, 0, len(m.Chunks))
	for i := range m.Chunks {
		if m.Chunks[i].S3Key != "" {
			keys = append(keys, at.Key(m.Chunks[i].S3Key))
		}
	}
	return keys
}
