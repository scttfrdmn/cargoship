package manifest

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

// maxChainDepth bounds how many versions ResolveEffective will walk. A dataset
// with more incremental versions than this is almost certainly a corrupt or
// looping chain; refusing to resolve is safer than silently truncating the
// reconstructed dataset.
const maxChainDepth = 10000

// ChainFetcher downloads an ancestor manifest by its UploadID, from the same
// bucket/prefix as the starting manifest. It returns a non-nil error if the
// ancestor cannot be fetched.
type ChainFetcher func(ctx context.Context, uploadID string) (*Manifest, error)

// ResolveEffective returns a manifest describing the COMPLETE dataset state as
// of m, by following the PreviousManifestID chain and merging files
// newest-wins per path (#552).
//
// Incremental `sync` uploads only changed files, so the newest manifest alone
// describes just that run's delta; unchanged files live in ancestor manifests.
// Without this, restore/verify of the latest version silently omit every file
// that hasn't changed since an earlier version. ResolveEffective reconstructs
// the full logical file set so a single (synthetic) manifest again describes the
// whole dataset.
//
// Each chunk keeps the format version of the manifest that wrote it
// (ChunkEntry.WriterVersion), so readers apply that version's rules to it (#971).
//
// Merge rules:
//   - Files are unioned newest-wins by Path: the newest manifest that contains a
//     path supplies its FileEntry (so a modified file uses its latest bytes).
//   - Each surviving FileEntry keeps its own S3Key, which still points at the
//     chunk that physically stores its bytes (S3Keys embed the origin UploadID,
//     so they are unique across versions — the extractor joins file→chunk by
//     S3Key, not by (chunk_id, shard_id), so the merge cannot collide).
//   - Chunks are the union (by S3Key) of every chunk a surviving file references.
//   - Top-level metadata (UploadID, bucket, encryption, ...) comes from m.
//
// If m has no PreviousManifestID it is returned unchanged. A cyclic chain, or
// one deeper than maxChainDepth, is an error — a corrupt chain must fail loudly
// rather than return a partial dataset.
//
// Deletes recorded by `sync --track-deletes` (Manifest.DeletedPaths) are honored
// as tombstones: a path deleted in a version is dropped from the reconstructed
// dataset (unless a still-newer version re-adds it). Limitation (tracked): a
// dataset that mixed direct-upload and chunked uploads across versions is not
// handled (the merged view assumes a consistent mode).
func ResolveEffective(ctx context.Context, m *Manifest, fetch ChainFetcher) (*Manifest, error) {
	if m == nil {
		return nil, errors.New("resolve effective manifest: nil manifest")
	}
	if m.PreviousManifestID == "" {
		return m, nil
	}
	chain, err := ResolveChain(ctx, m, fetch)
	if err != nil {
		return nil, err
	}
	return MergeChain(chain), nil
}

// ErrChainDatasetMismatch marks a version chain refused because an ancestor
// records another dataset than the versions after it (#1615).
var ErrChainDatasetMismatch = errors.New("the version chain links into another dataset")

// ChainDatasetMismatchError is ErrChainDatasetMismatch for one link of a
// chain: version UploadID, of a chain that records dataset Dataset, names
// Parent, which records ParentDataset, as the version before it. Nothing
// overrides the refusal, so it says how to remove the version (#1634 review).
type ChainDatasetMismatchError struct {
	UploadID, Dataset     string
	Parent, ParentDataset string
}

func (e *ChainDatasetMismatchError) Error() string {
	return fmt.Sprintf("resolve chain: upload %s names upload %s as the version before it, but %s records dataset %s "+
		"and the versions from %s on record %s. CargoShip never links versions of two datasets, so upload %s's "+
		"manifest was changed or put there by something else, and nothing is read through it. If upload %s isn't "+
		"yours, remove it with `cargoship delete` of its uploads/%s URL: the versions before it then read as before",
		e.UploadID, e.Parent, e.Parent, e.ParentDataset, e.UploadID, e.Dataset, e.UploadID, e.UploadID, e.UploadID)
}

// Unwrap returns ErrChainDatasetMismatch.
func (e *ChainDatasetMismatchError) Unwrap() error { return ErrChainDatasetMismatch }

// ResolveChain walks the PreviousManifestID chain from m (newest) back to the
// root, returning the manifests newest-first (chain[0] == m). A cycle, or a
// chain deeper than maxChainDepth, is an error — a corrupt chain must fail
// loudly rather than silently truncate the dataset. Callers that only need the
// merged view should use ResolveEffective; verify uses this to validate each
// version individually (single-manifest invariants hold per-manifest, not on
// the merged view).
//
// #1615: every version of a chain records the same DatasetID (NextVersion
// inherits it), so an ancestor that records another one than the versions
// after it is refused with ErrChainDatasetMismatch. PreviousManifestID was
// followed into any upload stored beside m: a planted manifest that named no
// data and linked to an unrelated upload resolved to that upload's files. A
// version that records no DatasetID (written before #521) is followed, as
// before; the chain's dataset is then the first one an older version records.
func ResolveChain(ctx context.Context, m *Manifest, fetch ChainFetcher) ([]*Manifest, error) {
	if m == nil {
		return nil, errors.New("resolve chain: nil manifest")
	}
	if fetch == nil {
		return nil, errors.New("resolve chain: nil fetcher")
	}
	chain := []*Manifest{m}
	seen := map[string]bool{m.UploadID: true}
	dataset := m.DatasetID
	cur := m
	for cur.PreviousManifestID != "" {
		prev := cur.PreviousManifestID
		if seen[prev] {
			return nil, fmt.Errorf("resolve chain: cycle at upload %q", prev)
		}
		if len(chain) >= maxChainDepth {
			return nil, fmt.Errorf("resolve chain: exceeds %d versions; refusing to resolve", maxChainDepth)
		}
		anc, err := fetch(ctx, prev)
		if err != nil {
			return nil, fmt.Errorf("resolve chain: fetch ancestor %q: %w", prev, err)
		}
		if anc == nil {
			return nil, fmt.Errorf("resolve chain: ancestor %q not found", prev)
		}
		// #1426: an ancestor fetched as prev that records another upload ID is
		// a copy put in its place, and names that upload's objects.
		if err := checkUploadID(anc, prev, ""); err != nil {
			return nil, fmt.Errorf("resolve chain: ancestor %q: %w", prev, err)
		}
		if anc.DatasetID != "" {
			if dataset != "" && anc.DatasetID != dataset {
				return nil, &ChainDatasetMismatchError{UploadID: cur.UploadID, Dataset: dataset,
					Parent: prev, ParentDataset: anc.DatasetID}
			}
			dataset = anc.DatasetID
		}
		seen[prev] = true
		chain = append(chain, anc)
		cur = anc
	}
	return chain, nil
}

// DependentUploads returns the upload IDs among `all` whose PreviousManifestID
// chain passes through targetUploadID — i.e. incremental versions that would
// become unrestorable if the target upload were deleted, because their effective
// view reaches the target's chunks by S3Key and their chain resolution walks the
// target's manifest. The target itself is excluded, and the result is
// deterministic (input order). Chains are walked in-memory (no fetch) with a
// per-walk visited guard against cycles; an ancestor not present in `all` simply
// ends that walk. Shared by chain-aware delete (#592) and versioning GC (#521).
func DependentUploads(targetUploadID string, all []*Manifest) []string {
	if targetUploadID == "" {
		return nil
	}
	byID := make(map[string]*Manifest, len(all))
	for _, m := range all {
		if m != nil && m.UploadID != "" {
			byID[m.UploadID] = m
		}
	}
	var deps []string
	for _, m := range all {
		if m == nil || m.UploadID == targetUploadID {
			continue
		}
		visited := map[string]bool{}
		for cur := m.PreviousManifestID; cur != ""; {
			if cur == targetUploadID {
				deps = append(deps, m.UploadID)
				break
			}
			if visited[cur] {
				break // cycle guard
			}
			visited[cur] = true
			parent, ok := byID[cur]
			if !ok {
				break // ancestor not among the provided manifests
			}
			cur = parent.PreviousManifestID
		}
	}
	return deps
}

// DatasetIDOf returns the stable dataset identity of m: its recorded DatasetID
// when set, else — for a legacy manifest written before dataset versioning
// (#521) — the UploadID of its chain root, derived by walking PreviousManifestID
// via fetch. A manifest with no chain is its own dataset root. fetch is only
// consulted for a legacy manifest that has a chain.
func DatasetIDOf(ctx context.Context, m *Manifest, fetch ChainFetcher) (string, error) {
	if m == nil {
		return "", errors.New("dataset id: nil manifest")
	}
	if m.DatasetID != "" {
		return m.DatasetID, nil
	}
	if m.PreviousManifestID == "" {
		return m.UploadID, nil
	}
	chain, err := ResolveChain(ctx, m, fetch)
	if err != nil {
		return "", err
	}
	return chain[len(chain)-1].UploadID, nil
}

// NextVersion computes the dataset identity and version ordinal for a new upload
// that follows prev, its incremental predecessor (#521). prev == nil (a first or
// forced-full sync) returns ("", 1): the caller leaves DatasetID empty and the
// pipeline starts a new dataset rooted at the new upload. Otherwise the new
// version inherits prev's dataset (via DatasetIDOf, falling back to prev's own
// UploadID if the chain root can't be resolved) and is ordinal prev+1 — a legacy
// predecessor with no recorded ordinal counts as version 1.
func NextVersion(ctx context.Context, prev *Manifest, fetch ChainFetcher) (datasetID string, ordinal int) {
	if prev == nil {
		return "", 1
	}
	id, err := DatasetIDOf(ctx, prev, fetch)
	if err != nil {
		id = prev.UploadID
	}
	ord := prev.VersionOrdinal
	if ord < 1 {
		ord = 1
	}
	return id, ord + 1
}

// NextFullVersion computes the dataset identity and version ordinal for a full
// version written on purpose in place of an incremental one: `sync --force`, or
// a fleet writer whose manifest cache expired (#1454). latest is the version it
// replaces as HEAD, read only for its identity. The new version builds on
// nothing (no previous link), so none of latest's objects is reused, but it
// continues latest's dataset, and restore, prune and the next sync treat it as
// the dataset's HEAD. Both used to start a new dataset, which split one
// directory's history in two.
//
// all is every manifest stored alongside latest, or nil when only latest is
// known. The new version is numbered after the highest version of latest's
// dataset among them, so it is HEAD even when the dataset forked and another
// branch is numbered higher than latest. all also resolves a legacy chain.
//
// ok is false, with ("", 1), when latest is nil or its dataset can't be
// determined (a legacy chain all doesn't hold): the caller starts a new
// dataset, as before.
func NextFullVersion(ctx context.Context, latest *Manifest, all []*Manifest) (datasetID string, ordinal int, ok bool) {
	if latest == nil {
		return "", 1, false
	}
	byID := make(map[string]*Manifest, len(all)+1)
	for _, m := range all {
		byID[m.UploadID] = m
	}
	byID[latest.UploadID] = latest
	fetch := func(_ context.Context, id string) (*Manifest, error) {
		if m, found := byID[id]; found {
			return m, nil
		}
		return nil, fmt.Errorf("manifest %s is not among those listed", id)
	}
	id, err := DatasetIDOf(ctx, latest, fetch)
	if err != nil {
		return "", 1, false
	}
	top := max(latest.VersionOrdinal, 1)
	for _, m := range all {
		if m.VersionOrdinal <= top {
			continue
		}
		if mid, err := DatasetIDOf(ctx, m, fetch); err == nil && mid == id {
			top = m.VersionOrdinal
		}
	}
	return id, top + 1, true
}

// OnlyHead reports whether latest is the only head of its dataset among all
// (#1890 review round 4): the one version of the dataset that no other
// continues, as `dataset prune` links them (descendantIndex). all is every
// manifest stored alongside latest, as for NextFullVersion. A full version
// written in place of latest records it (ReplacesManifestID) only then. In
// a forked dataset, latest, the highest-numbered head a `sync --force`
// replaces, may be another writer's tip, as when two agents shared a writer
// id: a full version recorded as continuing it would let a delete recorded
// after it excuse that writer's only copy of a file. A version whose dataset
// can't be told is taken for one of latest's, so the answer is no. latest is
// read as all stores it, when all holds it: a caller's latest may be the
// dataset as of it, merged.
func OnlyHead(ctx context.Context, latest *Manifest, all []*Manifest) bool {
	if latest == nil {
		return false
	}
	byID := make(map[string]*Manifest, len(all)+1)
	for _, m := range all {
		byID[m.UploadID] = m
	}
	if stored, found := byID[latest.UploadID]; found {
		latest = stored
	} else {
		byID[latest.UploadID] = latest
	}
	fetch := func(_ context.Context, id string) (*Manifest, error) {
		if m, found := byID[id]; found {
			return m, nil
		}
		return nil, fmt.Errorf("manifest %s is not among those listed", id)
	}
	id, err := DatasetIDOf(ctx, latest, fetch)
	if err != nil {
		return false
	}
	versions := []*Manifest{latest}
	seen := map[string]bool{latest.UploadID: true}
	for _, m := range all {
		if seen[m.UploadID] {
			continue
		}
		seen[m.UploadID] = true
		mid, err := DatasetIDOf(ctx, m, fetch)
		if err != nil {
			return false
		}
		if mid == id {
			versions = append(versions, m)
		}
	}
	children, _ := descendantIndex(versions)
	for i := range versions {
		if (len(children[i]) == 0) != (i == 0) {
			return false
		}
	}
	return true
}

// MergeChain merges a newest-first chain (from ResolveChain) into one effective
// manifest describing the full current dataset: files unioned newest-wins per
// path, deletes tombstoned, chunks the union (by S3Key) of those a surviving
// file references. Top-level metadata comes from the newest manifest. A
// single-element chain returns that manifest unchanged.
func MergeChain(chain []*Manifest) *Manifest {
	return mergeChain(chain, nil, false)
}

// MergeView is MergeChain as the view of the dataset a later merge builds
// on: the one a fleet writer's manifest cache saves (#691) and the one a
// prune compacts a kept version into (#1022). Its Files are MergeChain's,
// and its UnstoredFiles each entry with no S3Key that MergeChain's rule for
// a file renamed only in case still counts at its place (recaseLedger),
// where the view holds no stored file under that name, as a version records
// it, and a record of each path a type hide took out that the rule still
// counts, as no newer version renamed it (typeHiddenRecords, #2789).
//
// #2728 review round 6: the rule counts each entry, stored or not (round
// 5), while a merged view held only stored ones, so a merge over the view
// proved a rename the merge of the chain refused. Given v1 storing a.txt
// and recording A.txt with no S3Key, v2, whose source ignores case,
// storing b, and v3, on that source too, storing A.txt, the chain holds
// two files at the place before v3 and keeps a.txt, while over the view of
// v1 and v2, which held a.txt alone, v3 renamed it, and a later prune
// deleted its last copy and named nothing. A compaction dropped those
// entries too (#2747): the next version then read as a rename of a file
// the records no longer showed. Only a version written before #902 records
// such an entry, so a view of a dataset of none is MergeChain's.
//
// #2728 review round 7: apart from its Files. A compaction that held them
// in Files was read as a version that records them, so each reader of a
// dataset of the compaction alone read what MergeChain drops: verify failed
// each as a file that names no stored object, and restore and download
// failed on its empty key, where each passed the chain. A merge counts a
// version's UnstoredFiles as entries of it with no S3Key (withUnstored).
func MergeView(chain []*Manifest) *Manifest {
	return mergeChain(chain, nil, true)
}

// withUnstored is chain with each version's UnstoredFiles after its Files,
// each with no S3Key, as a version before #902 records such an entry, for a
// merge: those of a view (MergeView) are entries of the versions it merged,
// which the rule for a rename only in case counts (recaseLedger), and a
// merge decides nothing by an entry with no S3Key. A version's own entries
// keep their indexes. chain itself when no version holds any.
func withUnstored(chain []*Manifest) []*Manifest {
	if !slices.ContainsFunc(chain, func(m *Manifest) bool { return len(m.UnstoredFiles) > 0 }) {
		return chain
	}
	out := slices.Clone(chain)
	for depth, mm := range chain {
		if len(mm.UnstoredFiles) == 0 {
			continue
		}
		c := *mm
		c.Files = slices.Concat(mm.Files, mm.UnstoredFiles)
		for i := len(mm.Files); i < len(c.Files); i++ {
			c.Files[i].S3Key = "" // a record of the file, never a copy of it
		}
		c.UnstoredFiles = nil
		out[depth] = &c
	}
	return out
}

// mergeChain is MergeChain. recased, when not nil, is told of each stored
// entry it hides only because a newer version, whose source ignores case,
// renamed its file only in case (#2703, recaseLedger): of
// chain[depth].Files[i], with succ, the newest entry of the file since, as
// renamed, changed or renamed again. A prune keeps such an entry's file
// when the view holds succ (PrunePlan.DroppedPaths, #2728 review), so the
// rule that hides it lives here alone. view makes it MergeView.
func mergeChain(chain []*Manifest, recased func(depth, i int, succ entryAt), view bool) *Manifest {
	if len(chain) == 1 {
		return chain[0]
	}
	chain = withUnstored(chain) // #2728 review round 7
	newest := chain[0]

	// Walk newest -> oldest. The newest MENTION of a path wins, whether that
	// mention is a file (include) or a delete (tombstone). `decided` records
	// paths already resolved, so an older version can neither re-add a tombstoned
	// path nor override a newer file.
	//
	// Paths are compared in slash form, so a Windows path recorded with either
	// separator is one path (#1004).
	//
	// #1018: a split file has one entry per part (FileEntry.PartIndex), all with
	// its path. The version that decides a path supplies all of its parts; keying
	// by path alone kept only the first part.
	//
	// #1826: a Windows writer's version whose root is the newest version's
	// but for case keys its paths by the newest version's spelling of the
	// root (mergeKeys).
	//
	// #2195: a path that was a directory in one version and a file in a
	// newer one, or the reverse, is decided at its own path, so the newest
	// mention of it won there, and the older entries at the paths above or
	// below it stayed: a sync without --track-deletes records no tombstones
	// for them. The dataset held a file at d beside files under d/, and a
	// restore failed. A version's stored file at a path now hides the older
	// versions' entries at the paths above and below it (typedPaths): when
	// that version was written, the place was a file, so no file was under
	// it, and the places above it were directories.
	//
	// #2297: as that version's source compared names. On a source that
	// ignores case (SourceFoldsCase), the directory Dir/ that became the
	// file dir was one place, and the dataset kept Dir/x beside dir.
	// #2796: below its root, for an older version that records that its
	// source keeps case, of a macOS or Linux root.
	//
	// #2703: so were a.txt and A.txt, and a sync without --track-deletes
	// that found the file renamed only in case recorded no tombstone of the
	// old name, so HEAD held both, as the source never did, and a restore to
	// a destination that ignores case refused without --newest-name-wins. A
	// newer version's file now hides an older version's entry at its place
	// under another case of its ASCII letters, when the newer version records
	// that its source ignores case, as for a type change: the old and the new
	// name were one place there, and its scan records that the source keeps
	// case when a directory it reads holds two names equal but for case, so
	// the old name wasn't in the source then. A newer version whose source
	// keeps case, or that records nothing, hides nothing. #2728 review round
	// 4: and only a file it provably renamed: the versions before it held one
	// file at the place, and it holds one (recaseLedger). Any other place is
	// merged as before, keeping both. #2728 review: only the newer version's
	// answer decides, never the older one's. A fleet writer merges each version over its manifest
	// cache's view of the dataset, and a prune's compaction is one that later
	// versions build on, and a view records one answer for entries of
	// versions that recorded others: taking it, the merge over the view hid
	// what the merge of the chain kept. A view is only ever the older one, so
	// the merge over it is the merge of the chain. #2789: a view drops the
	// entries a type hide hid, which the rule counts in the chain (#2741,
	// item 3, recaseLedger), so over it a rename was proved that the chain
	// doesn't prove, and a prune that compacted such a view dropped the
	// older name, naming no drop. A view now records each path a type hide
	// took out that no newer version renamed (typeHiddenRecords).
	key, folds := mergeKeys(chain)
	renames := newRecaseLedger(chain, key, view) // #2728 review round 4
	fileByPath := make(map[string][]FileEntry)
	decided := make(map[string]bool)
	// #2728 review round 6: the places a rename decided, each the successor
	// of the file renamed (renamedTo).
	renamedTo := make(map[string]entryAt)
	var newer typedPaths              // the stored files of the versions newer than mm
	holds := make([]bool, len(chain)) // #2297 review round 3: whether the view holds an entry of each
	var typeHidden []entryAt          // #2789: the stored entries a type hide took out, for a view
	// #2796: whether each version reads a newer version's places, of a
	// source that ignores case, exactly up to that version's root
	// (typedPaths.hides), but for its entries under a Windows drive or UNC
	// root (windowsPlace), and whether a version older than each reads
	// them so, or whole.
	wins := make([]bool, len(chain)) // #2195: windowsVersion, once a version
	twoPart := make([]bool, len(chain))
	for depth, mm := range chain {
		wins[depth] = windowsVersion(mm)
		twoPart[depth] = recordsKeepingCase(mm)
	}
	olderWhole, olderTwoPart := make([]bool, len(chain)), make([]bool, len(chain))
	for depth := len(chain) - 2; depth >= 0; depth-- {
		olderWhole[depth] = olderWhole[depth+1] || !twoPart[depth+1] || wins[depth+1]
		olderTwoPart[depth] = olderTwoPart[depth+1] || twoPart[depth+1]
	}
	var roots []rootOf // chainRootsOf, once a type hide needs it
	for depth, mm := range chain {
		// #1982 review round 2: each path's key, once.
		keys := make([]string, len(mm.Files))
		// #1004: a manifest never tombstones a path it also stores. Its tombstones
		// used to be applied before its files, so a version that listed a file in
		// both (as the Windows separator mismatch produced) dropped it from the
		// dataset, and the next sync uploaded it again.
		stores := make(map[string]bool, len(mm.Files))
		for i := range mm.Files {
			keys[i] = key(depth, mm.Files[i].Path)
			if mm.Files[i].S3Key != "" {
				stores[keys[i]] = true
			}
		}
		for _, p := range mm.DeletedPaths {
			if k := key(depth, p); !stores[k] {
				decided[k] = true // tombstone: decided, not added
				// #2728 review round 6: an older entry at a place a rename
				// decided is of a file deleted before it, not the one renamed.
				delete(renamedTo, k)
			}
		}
		won := make(map[string]bool)   // paths this manifest decides
		taken := make(map[partOf]bool) // the parts taken from it
		full := fullKeys(mm)           // its file keys are full keys (ObjectKeys)
		// #1982: only a version whose paths mergeKeys respells can hold one
		// place under two spellings; any other keys each spelling as itself.
		var spelled map[string]string
		if folds != nil && folds[depth] {
			spelled = spellingsKept(mm, keys)
		}
		win := wins[depth] // #2195: a `\` of its paths is a separator too
		ignoresCase := foldsCase(mm)
		for i, f := range mm.Files {
			// #902: an entry with no S3Key was never stored (a failed run's manifest
			// recorded it anyway). Letting it win would hide an older version's
			// restorable copy behind an unrestorable one, so it decides nothing.
			if f.S3Key == "" {
				continue
			}
			k := keys[i]
			part := partOf{key: k, part: f.PartIndex}
			if keep, ok := spelled[k]; ok {
				s := slashed(true, f.Path)
				// #1982: another spelling of the root, of the same bytes.
				// #2809 review round 3: it needs no type-hide record of its
				// own. Both spellings have merge key k, which the recase
				// ledger counts as one file (recasePlace.work), so the
				// record of the spelling kept covers it.
				if keep != "" && keep != s {
					continue
				}
				part.spelling = s // two copies of one place, each kept whole
			}
			if decided[k] && !won[k] {
				if succ, ok := renamedTo[k]; ok && recased != nil {
					recased(depth, i, succ) // #2728 review round 6
				}
				continue
			}
			if taken[part] {
				continue
			}
			if pk := placeKey(win, k); newer.hides(pk, twoPart[depth] && !windowsPlace(pk)) {
				// #2809 review round 2: only an entry the ledger holds at
				// the end of the chain, not one it took as renamed.
				if _, renamed := renames.renamed(depth, i); view && !renamed {
					typeHidden = append(typeHidden, entryAt{depth, i})
				}
				// #2823 review round 2: and it decides its path, as the
				// newest mention of it. Each older version is read by its
				// own record (twoPart), so an older entry at the path can
				// be read in two parts where this one was read whole, and
				// HEAD held its older bytes in place of this one's.
				decided[k] = true
				continue
			}
			// #2728 review round 6: a rename decides the place, as the newest
			// mention of it does. An older entry there is the file renamed,
			// changed before, or one no record tells from it, and was taken
			// when the ledger couldn't compare it: of a version that records
			// no root, or another, or outside its root. HEAD then held the
			// old name with older bytes beside the new one.
			if succ, ok := renames.renamed(depth, i); ok { // #2703
				decided[k], renamedTo[k] = true, succ
				if recased != nil {
					recased(depth, i, succ)
				}
				continue
			}
			decided[k], won[k], taken[part] = true, true, true
			f.chainDepth = depth // #1043
			f.fullKey = f.fullKey || full
			f.cleanedKey = f.cleanedKey || cleanedFileKey(mm, &mm.Files[i]) // #2052
			// #2151: its key is resolved against its own version's prefix
			// and bucket, which the merged view, taking the newest's, would
			// drop.
			f.recordedIn = f.recordedIn.recordedUnder(mm, newest)
			fileByPath[k] = append(fileByPath[k], f)
			holds[depth] = true
		}
		// #2195: after its own files, which can't hide each other: one scan
		// can't find a file both at a path and under it. #2297: as its
		// source compares names. #2796: and below its root only, for an
		// older version that records that its source keeps case.
		var root recaseRoot
		if ignoresCase && olderTwoPart[depth] {
			if roots == nil {
				roots = chainRootsOf(chain)
			}
			root = recaseRootOf(mm, win, func(p string) string { return key(depth, p) }, roots[depth])
		}
		for i := range mm.Files {
			if mm.Files[i].S3Key != "" {
				newer.add(placeKey(win, keys[i]), ignoresCase, root, olderWhole[depth], olderTwoPart[depth])
			}
		}
	}

	// Union of all chunks by S3Key, then keep only those a surviving file references.
	chunkByKey := make(map[string]ChunkEntry)
	for _, mm := range chain {
		for _, c := range mm.Chunks {
			if _, ok := chunkByKey[c.S3Key]; !ok {
				// #971: the merged view takes the newest manifest's Version, so record
				// the writer's own version on each chunk. A v0.16-v0.23 root's chunks
				// carry the pre-#445 size estimate, which only that version marks as
				// untrustworthy.
				c.writerVersion = c.WriterVersion(mm.Version)
				c.recordedIn = c.recordedIn.recordedUnder(mm, newest) // #2151
				chunkByKey[c.S3Key] = c
			}
		}
	}
	needed := make(map[string]bool)
	for _, parts := range fileByPath {
		for _, f := range parts {
			needed[f.S3Key] = true
		}
	}

	eff := *newest // copy top-level metadata from the newest manifest
	// #2139 review of 413e2134, M1: the view is read unrooted only when every
	// version that records its rooted prefix was found moved. One that
	// wasn't may be held rooted, and the rooted reading, with its twins,
	// finds both layouts.
	for _, m := range chain {
		if IsRootedPrefix(m.Prefix) && NormalizePrefix(m.Prefix) == NormalizePrefix(newest.Prefix) && !m.readUnrooted {
			eff.readUnrooted = false
		}
	}
	// #1940: a check of balanced files vouches for the manifest it marks,
	// and the merged one holds the older versions' entries too.
	eff.RebalanceCheck = nil
	// The review of #2665, round 3: a view that holds an older version's
	// entry lists another upload's entries (EntryOwners).
	eff.merged = slices.Contains(holds[1:], true)
	// #2297 review round 3: so does the newest's record that its source
	// ignores case. The view compares names without case only when no
	// version it holds an entry of records that its source keeps case: a
	// version that excluded cs/, a directory that keeps case below a root
	// that ignores it, records true, while the view holds an older version's
	// cs/dir beside cs/Dir/x, whose scan saw both and recorded false, and
	// verify failed the pair from then on. Comparing exactly hides no file.
	// Round 4: a version that records nothing, as each before v0.54.0,
	// defers to the newest. Such a version's merge left Dir/x beside dir,
	// which a restore to a destination that ignores case refuses, and verify
	// passed it once it compared an upgraded dataset exactly.
	//
	// #2823 review round 2: a newest version that records nothing, too. Its
	// view recorded nothing while it held such a version's entry, so the
	// merge over it of a version whose source ignores case read that entry
	// whole (typedPaths), hiding a file the merge of the chain keeps, and a
	// view over it, counting no version that keeps case, compared names
	// without case where the view of the chain compares them exactly. A
	// view that records false reads compared exactly, as one that records
	// nothing does, and in two parts below a newer root, which keeps more:
	// the entries of its versions that recorded nothing are read so too.
	if !recordsKeepingCase(newest) {
		for depth, mm := range chain {
			if holds[depth] && recordsKeepingCase(mm) {
				eff.SourceFoldsCase = new(bool)
				break
			}
		}
	}
	eff.Files = make([]FileEntry, 0, len(fileByPath))
	var totalBytes int64
	for _, parts := range fileByPath {
		for _, f := range parts {
			eff.Files = append(eff.Files, f)
			totalBytes += f.Size // a part's Size is its own length
		}
	}
	// MergeView: and, apart from them, each entry with no S3Key the rule
	// still counts (#2728 review round 7).
	eff.UnstoredFiles = nil
	if view {
		for _, at := range renames.heldUnstored() {
			f := chain[at.depth].Files[at.i]
			// #2728 review round 8: only one a reader takes back
			// (validateUnstoredFiles).
			if len(fileByPath[key(at.depth, f.Path)]) == 0 && unstoredRecord(&f) == nil {
				eff.UnstoredFiles = append(eff.UnstoredFiles, f)
			}
		}
		eff.UnstoredFiles = append(eff.UnstoredFiles, typeHiddenRecords(chain, key, typeHidden, fileByPath)...)
	}
	eff.Chunks = make([]ChunkEntry, 0, len(needed))
	for key := range needed {
		if c, ok := chunkByKey[key]; ok {
			eff.Chunks = append(eff.Chunks, c)
		}
	}

	// Deterministic ordering so the reconstructed manifest is stable. #1982:
	// one path from two versions, newest first, so two such entries no longer
	// come out in either order from one merge to the next.
	sort.Slice(eff.Files, func(i, j int) bool {
		a, b := &eff.Files[i], &eff.Files[j]
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		if a.chainDepth != b.chainDepth {
			return a.chainDepth < b.chainDepth
		}
		return a.PartIndex < b.PartIndex
	})
	sort.Slice(eff.Chunks, func(i, j int) bool { return eff.Chunks[i].S3Key < eff.Chunks[j].S3Key })

	eff.TotalFiles = int64(len(eff.Files))
	eff.TotalChunks = len(eff.Chunks)
	eff.TotalBytes = totalBytes
	eff.DeletedPaths = nil // tombstones are resolved into the merged file set
	// Shard rollups are not recomputed: the effective manifest is for file/chunk
	// resolution (restore/verify join by S3Key), not shard-level statistics.

	return &eff
}

// typeHiddenRecords is, for MergeView, a record with no S3Key of each
// stored entry of chain at hidden that a newer version's file took out of
// the view because the path changed between a file and a directory (#2195,
// typedPaths): one for each such path, so a split file's parts, or a path
// two versions stored, are one record. A view so holds one record for each
// path a type hide took out, as many as the files a directory held when it
// became a file.
//
// #2789: the rule for a rename only in case counts each entry of the
// versions before the renaming one, a type hide's too (recaseLedger), and
// a view held only the entries the merge kept. Given v1, on a source that
// keeps case, storing a.txt and A.txt, v2 storing A.txt/f, and v3, on one
// that ignores case, storing A.TXT, the chain counts two files at the place
// before v3 and keeps a.txt, while over the compaction a prune of v1 makes
// of v2, which held a.txt alone, v3 renamed it: HEAD lost a.txt, and the
// prune, which judged the chain, named nothing. A merge over the view now
// counts the record, as a version's unstored entry (withUnstored), and
// decides as the merge of the chain does.
//
// #2809 review round 1: each such path, not only one beside a file the
// view holds under another case. That file can come in a version newer
// than the view: v1 storing A.txt, v2 A.txt/f, v3, keeping case, a.txt,
// and v4, ignoring case, A.TXT, so the chain keeps a.txt, while over a
// compaction of v2 v4 renamed it. And reading each version's paths for
// that test of the place made a view of 20,000 files with one type hide
// take 4 s.
//
// Round 2: each entry the ledger holds at the end of the chain, not one a
// newer version renamed (recaseLedger.renamed), which MergeChain leaves
// out of hidden. Given v1, keeping case, storing A.txt, v2, ignoring case,
// a.TXT, v3, keeping case, A.txt/f, and v4, ignoring case, A.TXT, the
// chain proves both renames and HEAD holds A.TXT alone, while a view of v3
// that recorded A.txt held two files at the place before v4, so the merge
// over it proved nothing and kept a stale a.TXT.
func typeHiddenRecords(chain []*Manifest, key func(depth int, p string) string, hidden []entryAt,
	fileByPath map[string][]FileEntry) []FileEntry {
	seen := map[string]bool{}
	var out []FileEntry
	for _, at := range hidden {
		f := &chain[at.depth].Files[at.i]
		k := key(at.depth, f.Path)
		if seen[k] || len(fileByPath[k]) > 0 {
			continue
		}
		seen[k] = true
		rec := FileEntry{Path: f.Path, Size: f.Size, ModTime: f.ModTime}
		if unstoredRecord(&rec) == nil {
			out = append(out, rec)
		}
	}
	return out
}

// partOf is a part of a file MergeChain takes from a version: of a place
// (its key), under one spelling of the root when the version holds the
// place under two of them (spellingsKept), and its PartIndex.
type partOf struct {
	key, spelling string
	part          int
}

// typedPaths is what the versions of a chain MergeChain has merged so far,
// the newer ones, say of the type of each place (#2195): the places they
// store a file at, which were files then, and the directories above those,
// which were directories. Places are compared by placeKey, as the source of
// the version that stored the file compares them (#2297): a version whose
// source ignores case says so of each spelling of the place, so its places
// are kept folded (foldASCII), apart from the others'. The zero value holds
// none.
//
// #2796: a place is folded whole, the root's part included, as a volume
// that ignores case compares it: on APFS /Data and /data are one directory,
// so under --allow-mixed-roots a version at /data storing the file /data/dir
// replaced the directory /Data/dir of a version at /Data; on Windows
// C:\data\sub replaces C:\Data\Sub. But the whole-key fold (#2741, item 1,
// which documented it as intended) hid the file /Data/dir/x of a version
// uploaded from Linux at /Data, a file in a real directory of another root,
// and a restore of HEAD left it out and said nothing. For an older version
// that records that its source keeps case, of a macOS or Linux root, a
// place is compared exactly up to the newer version's root and folded only
// below it (below), as the re-case rule compares (recaseRoot, #2728 review
// round 3): there the newer version's answer decides. Two files kept is a
// restore that can name a collision; one hidden is a file lost without a
// word.
//
// #2823 review round 1: only there, as each other hide is v0.54.0's. A
// version that records nothing, as each before v0.54.0, defers to the
// newer one (#2297 review round 4), and a Windows or UNC version's roots
// are one root however they are cased (chainRootsOf), so of v1 at
// C:\Data\Sub, recording nothing or keeping case, and v2 storing the file
// C:\data\sub, a restore to NTFS collided. A newer version that records no
// root, or a file outside it, is compared whole (unrooted).
//
// #2823 review round 2: an older entry is read by its own path, so one
// under a drive or UNC root is folded whole (windowsPlace) whatever version
// holds it, and a merged view's record, which is one for all its entries,
// decides the rest (MergeChain). A view that records false reads its
// entries in two parts, those of its versions that recorded true or nothing
// too, which the merge of the chain folds whole: the merge over a view can
// keep a file the merge of the chain hides, never the reverse
// (https://github.com/scttfrdmn/cargoship/issues/2831).
type typedPaths struct {
	exact, folded placeTypes
	// below is, by the root of each newer version whose source ignores
	// case (recaseRoot.at), the places of its files below that root,
	// folded (foldASCII); unrooted, folded, the places of its files
	// outside it, or of a version that records no root.
	below    map[string]*placeTypes
	unrooted placeTypes
}

// placeTypes is the places of typedPaths of one kind of source: those at
// which a file is stored, and the directories above them.
type placeTypes struct {
	files, dirs map[string]bool
}

// add records a stored file at place k of a version whose source ignores
// case when folds, under root, its recaseRoot. whole and twoPart are
// whether a version older than it reads places folded whole, and whether
// one reads them in two parts, up to the root and below it (hides): only
// the kinds of places those read are kept.
func (t *typedPaths) add(k string, folds bool, root recaseRoot, whole, twoPart bool) {
	if !folds {
		t.exact.add(k)
		return
	}
	if whole {
		t.folded.add(foldASCII(k))
	}
	if !twoPart {
		return
	}
	if !root.set || !strings.HasPrefix(k, root.at+"/") {
		t.unrooted.add(foldASCII(k)) // #2823 review round 1: whole, as in v0.54.0
		return
	}
	t.exact.add(k)
	p := t.below[root.at]
	if p == nil {
		if t.below == nil {
			t.below = map[string]*placeTypes{}
		}
		p = &placeTypes{}
		t.below[root.at] = p
	}
	p.add(foldASCII(k[len(root.at)+1:]))
}

// hides reports whether an older version's file at place k is no longer in
// the dataset: a newer version stores a file under k, so k was a directory
// since, or at a place above k, so k's directory was a file. A newer
// version whose source ignores case says so of k however its ASCII letters
// are cased: of the whole place, and when twoPart, the older version
// recording that its source keeps case, of a macOS or Linux root, only of
// the part below the newer version's root (#2796).
func (t *typedPaths) hides(k string, twoPart bool) bool {
	if t.exact.hides(k) {
		return true
	}
	if !twoPart {
		return t.folded.files != nil && t.folded.hides(foldASCII(k))
	}
	if t.unrooted.files != nil && t.unrooted.hides(foldASCII(k)) {
		return true
	}
	for at, p := range t.below {
		if strings.HasPrefix(k, at+"/") && p.hides(foldASCII(k[len(at)+1:])) {
			return true
		}
	}
	return false
}

// windowsPlace reports whether place k (placeKey) is under a Windows drive
// or UNC root, which is one root however it is cased (chainRootsOf), so an
// older entry there is read folded whole (typedPaths, #2823 review round 1).
// #2823 review round 2: of each entry, not of its version. A view records
// its newest version's root, and a view that held a Linux version's
// entries beside a Windows version's was a Windows writer's
// (windowsVersion), so it folded the Linux ones whole and hid a file the
// merge of the chain, comparing it in two parts, keeps.
func windowsPlace(k string) bool {
	if strings.HasPrefix(k, "//") || strings.HasPrefix(k, `\\`) {
		return true
	}
	if len(k) < 2 || k[1] != ':' {
		return false
	}
	if c := k[0] | 0x20; c < 'a' || c > 'z' {
		return false
	}
	return len(k) == 2 || k[2] == '/' || k[2] == '\\'
}

// entryAt is chain[depth].Files[i] of a chain MergeChain merges.
type entryAt struct{ depth, i int }

// recaseLedger tells MergeChain which of a chain's entries a newer version
// renamed only in case (#2703). #2728 review round 4: the rule hid an older
// entry whenever a newer version whose source ignores case stored a file at
// its place under another case. But that version proves a rename only of
// the one file the versions before it held there. Given v1, on a source that
// keeps case, storing a.txt and A.txt, two files, and v2, on one that ignores
// case, storing A.txt, changed, the merge hid v1's a.txt, and a prune of v1
// deleted its only copy and named nothing. A version renames the file at a
// place now only when:
//
//   - its source ignores case (SourceFoldsCase), so its scan, which records
//     that the source keeps case when a directory it lists holds two names
//     equal but for case, excluded or not, read one name at the place;
//   - it records files at the place under one spelling only, and stores
//     one (round 5: an entry with no S3Key counts, as a file it records);
//   - the versions before it, their tombstones applied and renames made,
//     held one file at the place, under another spelling, each entry
//     counted, stored or not (round 5). Its own tombstones don't count: a
//     scan that ignores case may read a deleted name through the new one,
//     and record no tombstone of it (round 5). The place is compared folded
//     whole, root included, so under --allow-mixed-roots /Data/a.txt of a
//     version at /Data counts beside /data/a.txt;
//   - and the two spellings are under its root, as its keys spell it, and
//     differ only below it (recaseRoot, round 3). Round 6: its root alone.
//     The root of the version that recorded the older spelling took part,
//     but a merged view, as a fleet writer's manifest cache saves it and as
//     a prune compacts it, records its newest version's root for every
//     entry, so a merge over the view and the merge of the chain compared
//     the older spelling under two roots, and disagreed: a version at "/"
//     or one that records none, holding /src/a.txt, and a view of it at
//     /src. The renaming version's source is the one that ignores case, and
//     only below its root, so what it proves rests on that root and the
//     spellings alone. A version that records no root proves nothing.
//
// Anything else, two files at the place before it, two in it, or a place it
// can't compare, proves nothing, and the place is merged as before #2703:
// each spelling is a path, and both are kept.
//
// #2741, item 3: the entries counted are each one the versions recorded,
// not those #2195's type hides left (typedPaths). Given v1, on a source that
// keeps case, storing a.txt and A.txt, v2 storing A.txt/f, and v3, on one
// that ignores case, storing A.TXT, the chain counts two files at the place
// before v3, and keeps a.txt beside A.TXT. A view of v1 and v2, as a fleet
// writer's cache saves it or as a prune compacts v2, holds no A.txt, and a
// merge over it took A.TXT for a.txt renamed, so a prune of v1 that compacted
// v2 left HEAD without a.txt, and named no drop of it (#2789). Such a view
// records A.txt in its UnstoredFiles now (typeHiddenRecords), so the merge
// over it counts both, as the chain does. An entry is renamed only when
// no tombstone of its name came first (round 5, renamed).
type recaseLedger struct {
	chain []*Manifest
	key   func(depth int, p string) string
	roots []recaseRoot // each version's (recaseRootOf)
	// hits is, by entry, the place folded whole of each stored entry at
	// whose place, below its root, a newer version whose source ignores
	// case stores a file under another spelling: the entries a rename may
	// hide.
	hits map[entryAt]string
	// places is each version's mentions of the places of the hits, and of
	// the entries with no S3Key for a view (MergeView), by place folded
	// whole.
	places map[string]*recasePlace
}

// recaseMention is a version's file or tombstone at a place (recasePlace).
type recaseMention struct {
	at   entryAt // a file's version and index; a tombstone's index is -1
	k    string  // its merge key, the spelling
	pk   string  // its place (placeKey)
	kind recaseKind
}

// recaseKind is what a recaseMention is, in the order a version's mentions
// of one spelling decide it (recasePlace.at).
type recaseKind uint8

const (
	// recaseStored is a stored file.
	recaseStored recaseKind = iota
	// recaseTombstone is a tombstone.
	recaseTombstone
	// recaseUnstored is a file a version records with no S3Key (#902): a
	// failed run's entry, or a reference to another's bytes. It holds no
	// copy, but the file was at the place all the same (#2728 review round
	// 5).
	recaseUnstored
)

// recasePlace is the mentions of one place folded whole, in chain order,
// newest first, and the renames each version made there (steps), by depth,
// worked out once.
type recasePlace struct {
	mentions []recaseMention
	steps    map[int]recaseStep
	// held is, by spelling, the newest mention of each the versions left
	// a file at, at the end of the chain (heldUnstored).
	held map[string]recaseMention
}

// recaseStep is a rename a version proved (recaseLedger): of the one file the
// versions before it held at the place, under from, to its one file there.
type recaseStep struct {
	from string
	to   recaseMention
}

// newRecaseLedger is chain's recaseLedger, its merge keys keyed by key
// (mergeKeys). It reads each stored entry's place once, folded below its
// root, and the places of the hits whole only when there are any. view
// (MergeView) has it also work out the places of the entries with no S3Key,
// for heldUnstored.
func newRecaseLedger(chain []*Manifest, key func(depth int, p string) string, view bool) *recaseLedger {
	l := &recaseLedger{chain: chain, key: key}
	if slices.ContainsFunc(chain[:max(len(chain)-1, 0)], foldsCase) {
		of := chainRootsOf(chain)
		l.roots = make([]recaseRoot, len(chain))
		for depth, mm := range chain {
			l.roots[depth] = recaseRootOf(mm, windowsVersion(mm), func(p string) string { return key(depth, p) }, of[depth])
		}
		l.hits = l.recaseHits()
	}
	places := map[string]*recasePlace{}
	for _, c := range l.hits {
		places[c] = &recasePlace{}
	}
	if view {
		for depth, mm := range chain {
			win := windowsVersion(mm)
			for i := range mm.Files {
				if mm.Files[i].S3Key == "" {
					places[foldASCII(placeKey(win, key(depth, mm.Files[i].Path)))] = &recasePlace{}
				}
			}
		}
	}
	if len(places) == 0 {
		return l
	}
	l.places = places
	for depth, mm := range chain {
		win := windowsVersion(mm)
		mention := func(at entryAt, p string, kind recaseKind) {
			k := key(depth, p)
			pk := placeKey(win, k)
			pl := l.places[foldASCII(pk)]
			if pl == nil {
				return
			}
			if kind == recaseTombstone && slices.ContainsFunc(pl.mentions, func(m recaseMention) bool {
				return m.at.depth == depth && m.kind == recaseStored && m.k == k
			}) {
				return // #1004: a version never tombstones a path it also stores
			}
			pl.mentions = append(pl.mentions, recaseMention{at: at, k: k, pk: pk, kind: kind})
		}
		// #2728 review round 5: every entry, stored or not. Counting only
		// the stored ones, v1, on a source that keeps case, held a.txt and
		// an unstored A.txt, and v2's A.txt, on one that ignores case,
		// proved a rename of a.txt it never made.
		for i := range mm.Files {
			kind := recaseStored
			if mm.Files[i].S3Key == "" {
				kind = recaseUnstored
			}
			mention(entryAt{depth, i}, mm.Files[i].Path, kind)
		}
		for _, p := range mm.DeletedPaths {
			mention(entryAt{depth, -1}, p, recaseTombstone)
		}
	}
	return l
}

// recaseHits is the hits of l (recaseLedger.hits), of l.roots.
func (l *recaseLedger) recaseHits() map[entryAt]string {
	var hits map[entryAt]string
	// spelled is, by re-case key under the root of a newer version whose
	// source ignores case (recaseRoot.key), the spelling of the files those
	// versions store there, or "\x00" for two. under is their roots.
	spelled := map[string]string{}
	var under []recaseRoot
	for depth, mm := range l.chain {
		win := windowsVersion(mm)
		for i := range mm.Files {
			if mm.Files[i].S3Key == "" {
				continue
			}
			k := l.key(depth, mm.Files[i].Path)
			pk := placeKey(win, k)
			if slices.ContainsFunc(under, func(r recaseRoot) bool {
				rk, ok := r.key(pk)
				by, seen := spelled[rk]
				return ok && seen && by != k
			}) {
				if hits == nil {
					hits = map[entryAt]string{}
				}
				hits[entryAt{depth, i}] = foldASCII(pk)
			}
		}
		// After its own files, which hide none of each other.
		if r := l.roots[depth]; foldsCase(mm) && r.set {
			if !slices.Contains(under, r) {
				under = append(under, r)
			}
			for i := range mm.Files {
				if mm.Files[i].S3Key == "" {
					continue
				}
				k := l.key(depth, mm.Files[i].Path)
				if rk, ok := r.key(placeKey(win, k)); ok {
					if by, seen := spelled[rk]; seen && by != k {
						k = "\x00"
					}
					spelled[rk] = k
				}
			}
		}
	}
	return hits
}

// heldUnstored is, in place order, the entries with no S3Key chain's
// recaseLedger holds at the end of the chain: each the newest mention of a
// spelling the versions left a file at (recasePlace.work), when it is one
// with no S3Key. Only a ledger made for a view (newRecaseLedger) works out
// every place of such an entry.
func (l *recaseLedger) heldUnstored() []entryAt {
	var out []entryAt
	for _, c := range slices.Sorted(maps.Keys(l.places)) {
		pl := l.places[c]
		pl.work(l)
		for _, k := range slices.Sorted(maps.Keys(pl.held)) {
			if m := pl.held[k]; m.kind == recaseUnstored {
				out = append(out, m.at)
			}
		}
	}
	return out
}

// renamed reports whether a newer version renamed chain[depth].Files[i], a
// stored entry, only in case (recaseLedger), and succ, the newest stored
// entry of its file since: renamed, changed under that name, or renamed
// again. #2728 review round 5:
//
//   - A tombstone of its name before the first rename ends it there. A file
//     at the place since is another, however a newer version renames that
//     one: given v1 storing a.txt, v2 deleting it, v3 storing a new a.txt and
//     v4, on a source that ignores case, storing A.txt, v4 renamed v3's
//     file, not v1's.
//   - A tombstone after a rename ends the renamed file, and the entry stays
//     hidden: it is the file under its old name, which the rename took out
//     of the dataset before the file was deleted.
//   - And a rename ends the entry's name, as a tombstone does (round 6).
//     Round 5's model test had a file recorded at its old name again once
//     a rename took it away, with no S3Key, bring the entry back, as the
//     newest copy of the name: given v1 storing a.txt, v2, on a source that
//     ignores case, storing A.txt, and v3 deleting A.txt and recording a.txt
//     with no S3Key, renamed back, the merge held v1's a.txt. But a view of
//     v1 and v2, as a fleet writer's manifest cache saves it and as a prune
//     compacts it, holds A.txt alone, so the merge over it held nothing at
//     a.txt, and a prune that compacted v2 took a.txt out of HEAD and named
//     nothing. No view holds an entry its merge hid, so the merge of the
//     chain brings none back either. A stored entry at the name since
//     decides it in the merge, which takes that one.
func (l *recaseLedger) renamed(depth, i int) (succ entryAt, ok bool) {
	c, hit := l.hits[entryAt{depth, i}]
	if !hit {
		return entryAt{}, false
	}
	pl := l.places[c]
	pl.work(l)
	own := l.key(depth, l.chain[depth].Files[i].Path)
	cur := own // the file's name, or "" once it is deleted
	for d := depth - 1; d >= 0; d-- {
		if st, renamed := pl.steps[d]; renamed && cur != "" && st.from == cur {
			cur, succ, ok = st.to.k, st.to.at, true
			continue
		}
		if cur == "" {
			continue
		}
		at, kind, mentioned := pl.at(d, cur)
		switch {
		case !mentioned:
		case kind == recaseTombstone && !ok:
			return entryAt{}, false // deleted before a rename: not renamed
		case kind == recaseTombstone:
			cur = "" // renamed, then deleted: succ is the last of it
		case kind == recaseStored && ok:
			succ = at
		}
	}
	return succ, ok
}

// at is the version at depth's mention of the place under spelling k, if it
// has one: its entry and kind. A stored file is taken over a tombstone,
// which the version doesn't record of a path it stores (#1004), and a
// tombstone over an unstored file, which, holding no copy, doesn't keep the
// path from being deleted.
func (pl *recasePlace) at(depth int, k string) (at entryAt, kind recaseKind, mentioned bool) {
	for _, m := range pl.mentions {
		if m.at.depth == depth && m.k == k && (!mentioned || m.kind < kind) {
			at, kind, mentioned = m.at, m.kind, true
		}
	}
	return at, kind, mentioned
}

// work works out, once, the renames each version made at the place
// (recaseStep): it walks the versions oldest first, holding the spellings
// the versions so far left a file at.
func (pl *recasePlace) work(l *recaseLedger) {
	if pl.steps != nil {
		return
	}
	pl.steps = map[int]recaseStep{}
	held := map[string]recaseMention{}
	for end := len(pl.mentions); end > 0; {
		depth, start := pl.mentions[end-1].at.depth, end-1
		for start > 0 && pl.mentions[start-1].at.depth == depth {
			start--
		}
		ms := pl.mentions[start:end]
		end = start
		// One per spelling of the version's files, stored or not (round 5): a
		// split file's parts are one, named by a stored part when one is.
		var files []recaseMention
		for _, m := range ms {
			if m.kind == recaseTombstone {
				continue
			}
			switch j := slices.IndexFunc(files, func(s recaseMention) bool { return s.k == m.k }); {
			case j < 0:
				files = append(files, m)
			case m.kind == recaseStored:
				files[j] = m
			}
		}
		// Round 5's model test: the files the versions before it left, before
		// its own tombstones. Applied first, v1, on a source that keeps case,
		// holding a.txt and A.TXT, and v2, on one that ignores case, deleting
		// a.txt and storing A.txt, proved a rename of A.TXT. But a scan that
		// reads a deleted name through the new one, as one that ignores case
		// may, records no tombstone of it, so v2's record is also that of
		// a.txt renamed and A.TXT deleted.
		if l.roots != nil && foldsCase(l.chain[depth]) && len(files) == 1 && files[0].kind == recaseStored && len(held) == 1 {
			to, r := files[0], l.roots[depth]
			rk, ok := r.key(to.pk)
			for from, was := range held {
				if wk, under := r.key(was.pk); from != to.k && ok && under && wk == rk {
					pl.steps[depth] = recaseStep{from: from, to: to}
					delete(held, from)
				}
			}
		}
		for _, m := range ms {
			if m.kind == recaseTombstone {
				delete(held, m.k)
			}
		}
		for _, m := range files {
			held[m.k] = m
		}
	}
	pl.held = held
}

// recaseRoot is a version's root as its merge keys spell it, for the
// re-case rule (#2703). #2728 review round 3: the rule folded the whole key,
// root included, but mergeKeys spells a macOS or Linux root as recorded, so
// under --allow-mixed-roots a version at /data whose source ignores case
// hid the file /Data/a.txt of a version at /Data, another directory on the
// source that recorded it. Only the part of a key below its version's root
// is folded now, and two versions' places compare only under one root, as
// their keys spell it. Round 6: under the root of the version that renames,
// alone (recaseLedger), and a version that records none proves nothing.
type recaseRoot struct {
	at  string // the root's place, without a trailing "/"
	set bool   // the version records a root
}

// recaseRootOf is mm's recaseRoot: its SourcePath keyed as key keys its
// paths, in place form (placeKey) and cleaned, a UNC root's two leading
// slashes kept when the chain reads it as one (of, chainRootsOf). #2728
// review round 6: path.Clean made them one, so no path of a UNC source was
// under its root, and no rename there was found.
func recaseRootOf(mm *Manifest, win bool, key func(string) string, of rootOf) recaseRoot {
	if mm.SourcePath == "" {
		return recaseRoot{}
	}
	at := cleanUNC(placeKey(win, key(mm.SourcePath)), uncSpelled(of.key))
	return recaseRoot{at: strings.TrimSuffix(at, "/"), set: true}
}

// key is place k's re-case key under r: r and the part of k below it,
// folded (foldASCII), or false when k isn't under r or r is no root.
func (r recaseRoot) key(k string) (string, bool) {
	if !r.set || !strings.HasPrefix(k, r.at+"/") {
		return "", false
	}
	return r.at + "\x00" + foldASCII(k[len(r.at)+1:]), true
}

// add records a stored file at place k.
func (p *placeTypes) add(k string) {
	if p.files == nil {
		p.files, p.dirs = map[string]bool{}, map[string]bool{}
	}
	p.files[k] = true
	for d := parentPlace(k); d != ""; d = parentPlace(d) {
		if p.dirs[d] {
			break // and every directory above it
		}
		p.dirs[d] = true
	}
}

// hides is typedPaths.hides of the places p holds, k as they are kept.
func (p *placeTypes) hides(k string) bool {
	if p.files == nil {
		return false
	}
	if p.dirs[k] {
		return true
	}
	for d := parentPlace(k); d != ""; d = parentPlace(d) {
		if p.files[d] {
			return true
		}
	}
	return false
}

// parentPlace returns the directory place k is in, a slash-form key, or ""
// at the top: above "/a" and "a" there is none that a version stores a file
// at.
func parentPlace(k string) string {
	i := strings.LastIndex(k, "/")
	if i <= 0 {
		return ""
	}
	return k[:i]
}

// placeKey is k, the key of a path a version records (mergeKeys), as typed
// places compare it: in slash form, with a Windows writer's `\` a separator
// too (windowsVersion). A macOS or Linux name may hold a `\`, so another
// version's isn't split there.
func placeKey(win bool, k string) string {
	return slashed(win, k)
}

// PathTypeCollision is a file of a manifest that other files of it are
// under (PathTypeCollisions): Path, as recorded, Files the files under it,
// and Under the first of those in path order.
type PathTypeCollision struct {
	Path, Under string
	Files       int
}

// PathTypeCollisions returns, in path order, each file m holds that other
// files of it are under (#2195). No scan finds a file both at a path and
// under it, and a restore of both fails: one of them is written where the
// other is. A merge of a chain hides an older version's entry at a place a
// newer version stores a file above or below (MergeChain), so m holds such
// a pair only when one version does, as a version a `dataset prune`
// compacted from a chain merged before #2195 may. A split file is one file.
//
// #2297: places are compared as m's source compares names: of a source
// that ignores case (SourceFoldsCase), dir beside Dir/x is such a pair,
// which a restore to a destination that ignores case refuses. A merged
// view records its newest version's answer, but when a version it holds a
// file of records that its source keeps case, the view records that too,
// and its names are compared exactly (MergeChain, #2297 review rounds 3
// and 4). The merge itself hides by each newer version's own answer, and
// folds only ASCII letters, since folding more than the source does would
// hide a file. Here folding more only names a pair, so names fold as a
// restore to a destination that ignores case and normalization folds them
// (foldsFully, #2297 review): Ä/x beside ä is one too, as the restore
// finds it.
func PathTypeCollisions(m *Manifest) []PathTypeCollision {
	if m == nil {
		return nil
	}
	win, folds := windowsVersion(m), foldsCase(m)
	paths := make(map[string]string, len(m.Files)) // place -> the path recorded
	for i := range m.Files {
		if f := &m.Files[i]; f.S3Key != "" {
			k := placeKey(win, filepath.ToSlash(f.Path))
			if folds {
				k = foldedKey(k, foldsFully, true)
			}
			if _, seen := paths[k]; !seen {
				paths[k] = f.Path
			}
		}
	}
	under := make(map[string][]string) // a file's place -> the places of the files under it
	for k := range paths {
		for d := parentPlace(k); d != ""; d = parentPlace(d) {
			if _, file := paths[d]; file {
				under[d] = append(under[d], k)
			}
		}
	}
	var out []PathTypeCollision
	for d, ks := range under {
		out = append(out, PathTypeCollision{Path: paths[d], Under: paths[slices.Min(ks)], Files: len(ks)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// CheckPathTypes adds to res an error for each file of m, a dataset, that
// other files of it are under (PathTypeCollisions, #2195), and records the
// "path-types" check. verify passed such a dataset, and a restore of it
// failed.
func CheckPathTypes(res *ValidationResult, m *Manifest) {
	cs := PathTypeCollisions(m)
	// #2297: of a source that ignores case, Dir/x is under dir.
	var source, before string
	if m != nil && foldsCase(m) {
		source, before = " (its source ignores case)", ", or before #2297 when their names differ only in case"
	}
	for _, c := range cs {
		res.AddError(fmt.Sprintf("file[%s].type", c.Path), "a file no other file is under", c.Under,
			fmt.Sprintf("File %s is also the directory of %d other file(s) (%s among them), so a restore of them fails: "+
				"no scan finds a file at a path and under it%s. A version a `cargoship dataset prune` compacted from a "+
				"chain merged before #2195 can hold them so%s. `cargoship sync --force` of the source uploads it as a "+
				"full version", c.Path, c.Files, c.Under, source, before))
	}
	if res.Checks == nil {
		res.Checks = map[string]bool{}
	}
	res.Checks["path-types"] = len(cs) == 0
}

// mergeKeys returns how MergeChain keys path p of chain[depth]: in slash
// form (#1004), and, when that version is a Windows writer's whose root is
// the newest version's but for case, with the root spelled as the newest
// version spells it (#1826). NTFS and SMB compare names without case, and
// GetFullPathName keeps the case the user typed, so `C:\Data` and `c:\data`
// are one root, and `C:\Data\x` and `c:\data\x` one file, of which the
// newest mention wins. The names under the root keep their case: two that
// differ only in it can be two files, in a case-sensitive directory or a
// POSIX restore of one. A path that isn't under its root as spelled, but
// for case, keeps its spelling.
//
// #1982: every path under the root but for case, of every version of the
// root, its tombstones too, and the newest version's. Only a version whose
// root was spelled otherwise was respelled, so a --track-deletes sync from
// the root's other spelling recorded the deletion of a file as the older
// version stored it, and its tombstone, keyed as written, named no entry:
// the deleted file stayed in the dataset. And a version that holds a file
// under both spellings, as a v0.51.1 compaction of such a chain does, kept
// the other spelling's copy beside a newer version's when its root was the
// newest one's as spelled, one place from two versions.
//
// folds[depth] reports whether it respells chain[depth]'s paths, and is nil
// when it respells none (#1982 review round 2): only such a version can hold
// one place under two spellings (spellingsKept).
func mergeKeys(chain []*Manifest) (key func(depth int, p string) string, folds []bool) {
	plain := func(_ int, p string) string { return filepath.ToSlash(p) }
	if len(chain) < 2 || chain[0] == nil || chain[0].SourcePath == "" {
		return plain, nil
	}
	roots := chainRootsOf(chain)
	to := roots[0].key
	if !roots[0].win {
		return plain, nil // a macOS or Linux root keeps its case (rootOf.same)
	}
	// same holds of two keys that differ only in case when either is a
	// Windows writer's, and then both are (chainRootsOf). Each rune of one is
	// then of the width of the other's at that place (sameButCase), so the
	// respelling below lines up byte for byte: a `\` it copies lands on a "/"
	// of the newest root. A case pair of two widths is two roots.
	folds = make([]bool, len(chain))
	for d, r := range roots {
		folds[d] = r.ok && r.same(roots[0])
	}
	n := len(to)
	return func(depth int, p string) string {
		if !folds[depth] || len(p) < n || len(p) > n && p[n] != '/' && p[n] != '\\' ||
			spelledAs(p[:n], to) || !sameButCase(slashed(true, p[:n]), to) {
			return filepath.ToSlash(p)
		}
		b := []byte(to)
		for i := range n {
			if p[i] == '\\' {
				b[i] = '\\' // the separator as the path spells it
			}
		}
		return filepath.ToSlash(string(b) + p[n:])
	}, folds
}

// spelledAs reports whether root, a path's first len(to) bytes, is to, a
// root key, as spelled, but for a `\` where to has a "/": then mergeKeys
// keys the path as it is, with nothing to respell (#1982 review round 2).
func spelledAs(root, to string) bool {
	for i := range len(to) {
		if c := root[i]; c != to[i] && (c != '\\' || to[i] != '/') {
			return false
		}
	}
	return true
}

// spellingsKept returns, for each place (key) where mm, at depth of a
// merged chain, holds a file under more than one spelling of its root, the
// spelling MergeChain keeps (#1982). A v0.51.1 dataset prune compacted a
// chain whose root changed case into such a version, keying raw paths.
// When every spelling holds the same bytes (sameBytes), they are one file,
// and the one under mm's root as recorded is kept, or else the first in
// order. When they don't, "": each is kept, and a restore refuses. Nothing
// mm records orders the copies. The one under the root as recorded can be
// the older, and a file's modification time is the source's, which a
// restore that keeps old times sets back. A spelling is a path in slash
// form, so a path recorded with either separator is one spelling (#1004).
// keys are the keys of mm's paths.
//
// #1982 review round 2: it grouped every entry of every version by key and
// spelling, so MergeChain took twice its time. It now notes each key's first
// spelling, and groups only the entries of a key with a second one.
func spellingsKept(mm *Manifest, keys []string) map[string]string {
	first := make(map[string]string, len(mm.Files)) // key -> the path first stored at it
	var multi map[string]bool                       // the keys with a second spelling
	for i := range mm.Files {
		f := &mm.Files[i]
		if f.S3Key == "" {
			continue // never stored (#902)
		}
		if p0, ok := first[keys[i]]; !ok {
			first[keys[i]] = f.Path
		} else if p0 != f.Path && slashed(true, p0) != slashed(true, f.Path) {
			if multi == nil {
				multi = make(map[string]bool)
			}
			multi[keys[i]] = true
		}
	}
	if multi == nil {
		return nil
	}
	at := make(map[string]map[string][]FileEntry, len(multi)) // key -> spelling -> entries
	for i := range mm.Files {
		f, k := &mm.Files[i], keys[i]
		if f.S3Key == "" || !multi[k] {
			continue
		}
		if at[k] == nil {
			at[k] = make(map[string][]FileEntry)
		}
		s := slashed(true, f.Path)
		at[k][s] = append(at[k][s], *f)
	}
	root := strings.TrimSuffix(slashed(true, mm.SourcePath), "/") + "/"
	kept := make(map[string]string, len(at))
	for k, spellings := range at {
		names := slices.Sorted(maps.Keys(spellings))
		keep := names[0]
		for _, s := range names {
			if strings.HasPrefix(s, root) {
				keep = s
				break
			}
		}
		for _, s := range names {
			if !samePartsBytes(spellings[keep], spellings[s]) {
				keep = ""
				break
			}
		}
		kept[k] = keep
	}
	return kept
}

// samePartsBytes reports whether a and b, the entries of one file under two
// spellings, hold the same bytes, part by part (sameBytes).
func samePartsBytes(a, b []FileEntry) bool {
	if len(a) != len(b) {
		return false
	}
	for _, e := range a {
		i := slices.IndexFunc(b, func(o FileEntry) bool { return o.PartIndex == e.PartIndex })
		if i < 0 || !sameBytes(e, b[i]) {
			return false
		}
	}
	return true
}

// sameBytes reports whether a and b, two entries of one version, are known
// to hold the same bytes (#1982): of one size, and with one checksum, or
// one content hash, or at one offset of one chunk. Without a record that
// says so they are taken as two contents.
func sameBytes(a, b FileEntry) bool {
	switch {
	case a.Size != b.Size:
		return false
	case a.Checksum != "" && b.Checksum != "":
		return a.Checksum == b.Checksum
	case a.ContentHash != "" && b.ContentHash != "":
		return a.ContentHash == b.ContentHash
	}
	return a.S3Key == b.S3Key && a.ArchiveOffset > 0 && a.ArchiveOffset == b.ArchiveOffset
}

// ChainRoot is a source root (SourcePath) that versions of a chain record,
// and those versions' upload IDs, newest first.
type ChainRoot struct {
	SourcePath string
	UploadIDs  []string
}

// MixedSourceRoots returns the source roots the versions of chain, newest
// first (ResolveChain), record when they differ: the newest version's root
// first, then each older one in the order it first appears. It returns nil
// when they agree (#1713).
//
// MergeChain keys files by their whole path and takes the newest version's
// SourcePath. When the versions were uploaded from different directories (an
// `upload --incremental --prev-manifest` of a parent from another directory),
// a file the newer root replaced doesn't replace the older root's copy, and a
// restore writes the older root's files under their whole path. That keying
// is shared with sync, whose chains share one root, so it stays. Readers use
// this to say so instead. A version that records no SourcePath is left out,
// and roots are compared as OutsideSourceRoot compares paths (cleanSlash):
// `C:\data\` and `C:\data` are one root on any OS (#1735 review), and so
// are a Windows writer's relative "C:foo" and `C:foo\`, or "data" and
// `.\data`, while `\\srv\share` isn't /srv/share (#1785). Nor is
// `//srv/share`, as a Windows writer has recorded that root since v0.45.0,
// with its files spelled so, and it is `\\srv\share`; but one no version of
// which records a file so is /srv/share, as a ghostship writer on POSIX
// recorded a root configured so (uncRoot, #1833 review).
//
// #1826: a Windows writer's roots that differ only in case are one root:
// `C:\data` and `c:\data`, `C:\Data` and `C:\data`, `\\server\share` and
// `\\SERVER\share`. NTFS and SMB compare names without case, and
// GetFullPathName keeps the case the user typed, so each spelling names one
// directory. A macOS or Linux root is compared with its case, even on a
// case-insensitive volume such as macOS's default, so spell it as the
// version records it (rootOf.same).
func MixedSourceRoots(chain []*Manifest) []ChainRoot {
	// A version whose files say its root is a UNC one, or a Windows
	// writer's, says it of every version that records the root so, but for
	// case, including one that records no file, as a deletion-only version
	// (chainRootsOf).
	of := chainRootsOf(chain)
	var roots []ChainRoot
	var keys []rootOf
	for i, m := range chain {
		if !of[i].ok {
			continue
		}
		j := slices.IndexFunc(keys, of[i].same)
		if j < 0 {
			j = len(roots)
			keys = append(keys, of[i])
			roots = append(roots, ChainRoot{SourcePath: m.SourcePath})
		}
		roots[j].UploadIDs = append(roots[j].UploadIDs, m.UploadID)
	}
	if len(roots) < 2 {
		return nil
	}
	return roots
}
