package manifest

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// randomDataset1891 is a dataset of random versions, for #1891 review round
// 2's differential test: full versions (a first upload, or `sync --force`,
// recording the version it replaces or not), incrementals on a random earlier
// version (so the dataset forks, and versions share ordinals), tombstones of
// syncs that track deletes, split files, unstored entries, chunked versions,
// and paths under three spellings of one Windows root with either separator
// (#1004, #1826). With foreign, the first version builds on a version that
// isn't one of the dataset's: one recorded before #521, with no DatasetID, so
// the chain resolves (#1615), and not kept.
func randomDataset1891(r *rand.Rand, foreign bool) (vs []*Manifest, other *Manifest) {
	roots := []string{`C:\Data`, `c:\DATA`, `C:\data`}
	names := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	tds := []*bool{nil, tracked(true), tracked(false)}
	entries := func(id, root string, chunked bool, picks []string) []FileEntry {
		var out []FileEntry
		for _, n := range picks {
			sep := `\`
			if r.IntN(4) == 0 {
				sep = "/"
			}
			parts := 1
			if r.IntN(6) == 0 {
				parts = 2
			}
			for p := range parts {
				key := "uploads/" + id + "/files/" + n + "." + strconv.Itoa(p)
				if chunked {
					key = "uploads/" + id + "/shard-0/chunk-0.tar.zst"
				}
				if r.IntN(10) == 0 {
					key = "" // never stored (#902)
				}
				out = append(out, FileEntry{Path: root + sep + n, S3Key: key, Size: int64(r.IntN(3)), PartIndex: p})
			}
		}
		return out
	}
	pick := func(k int) []string {
		var out []string
		for _, n := range names {
			if r.IntN(len(names)) < k {
				out = append(out, n)
			}
		}
		return out
	}
	if foreign {
		other = &Manifest{UploadID: "x0", SourcePath: roots[0], Files: entries("x0", roots[0], false, pick(5))}
	}
	nv := 2 + r.IntN(8)
	for i := range nv {
		id := "u" + strconv.Itoa(i+1)
		root := roots[r.IntN(len(roots))]
		m := &Manifest{UploadID: id, DatasetID: "u1", SourcePath: root, TrackDeletes: tds[r.IntN(len(tds))],
			CreatedAt: t0.Add(time.Duration(i) * time.Hour)}
		full := i == 0 || r.IntN(4) == 0
		chunked := r.IntN(5) == 0
		switch {
		case i == 0:
			m.VersionOrdinal = 1
			if foreign {
				m.PreviousManifestID = other.UploadID
			}
		case full:
			for _, v := range vs {
				m.VersionOrdinal = max(m.VersionOrdinal, v.VersionOrdinal+1)
			}
			if r.IntN(2) == 0 {
				m.ReplacesManifestID = vs[r.IntN(len(vs))].UploadID
			}
		default:
			parent := vs[len(vs)-1]
			if r.IntN(3) == 0 {
				parent = vs[r.IntN(len(vs))]
			}
			m.PreviousManifestID, m.VersionOrdinal = parent.UploadID, parent.VersionOrdinal+1
		}
		if full && i > 0 || i == 0 {
			m.Files = entries(id, root, chunked, pick(6))
		} else {
			m.Files = entries(id, root, chunked, pick(2))
		}
		if chunked && len(m.Files) > 0 {
			m.Chunks = []ChunkEntry{{S3Key: "uploads/" + id + "/shard-0/chunk-0.tar.zst"}}
		}
		if i == 0 && foreign {
			m.TrackDeletes = tds[r.IntN(2)] // a tombstone of the other dataset's file
		}
		if m.TrackDeletes == nil || *m.TrackDeletes {
			for _, n := range pick(2) {
				m.DeletedPaths = append(m.DeletedPaths, root+`\`+n)
			}
		}
		vs = append(vs, m)
	}
	return vs, other
}

// TestDroppedPathsByEntries_AsEachKeptViewMerged is #1891 review round 2's
// differential test. A delete keeps every other version of the dataset, and
// DroppedPaths merged each one's chain, so it took time in the versions times
// the files. DroppedPathsByEntries reads each version's own entries once. Over
// random datasets it must name the same files as merging each kept version
// that resolves without the deleted one (the slow way, DroppedPaths when no
// entry names an object the delete removes), hold the same places, and so
// judge the same unrecorded drops and promise. KeepLastOf must name the same
// --keep-last as PlanKeepLast of every version but one does, when that plan
// prunes the deleted version alone.
func TestDroppedPathsByEntries_AsEachKeptViewMerged(t *testing.T) {
	ctx := context.Background()
	r := rand.New(rand.NewPCG(1891, 2))
	counts := map[string]int{}
	for trial := range 3000 {
		vs, other := randomDataset1891(r, trial%3 == 0)
		target := vs[r.IntN(len(vs))]
		all, without := map[string]*Manifest{}, map[string]*Manifest{}
		var keep []*Manifest
		for _, v := range vs {
			all[v.UploadID] = v
			if v != target {
				without[v.UploadID] = v
				keep = append(keep, v)
			}
		}
		if other != nil {
			all[other.UploadID], without[other.UploadID] = other, other
		}
		// A compacted version names the deleted version's objects (#1022).
		var gone func(*Manifest, *FileEntry) bool
		if trial%2 == 1 {
			for _, v := range keep {
				for i := range v.Files {
					if f := &v.Files[i]; r.IntN(5) == 0 && f.S3Key != "" {
						f.S3Key = "uploads/" + target.UploadID + "/files/" + f.Path[len(f.Path)-1:] + ".0"
					}
				}
			}
			gone = func(_ *Manifest, f *FileEntry) bool {
				return strings.HasPrefix(f.S3Key, "uploads/"+target.UploadID+"/")
			}
		}
		name := fmt.Sprintf("trial %d: target %s of %d versions, foreign %v, gone %v", trial, target.UploadID, len(vs),
			other != nil, gone != nil)
		prune := []*Manifest{target}

		// The slow way: merge each kept version that resolves without it.
		var resolvable []*Manifest
		for _, k := range keep {
			if _, err := ResolveChain(ctx, k, chainFetch(without)); err == nil {
				resolvable = append(resolvable, k)
			}
		}
		ref := &PrunePlan{Keep: resolvable, Prune: prune}
		var want []string
		if gone == nil {
			var err error
			want, err = ref.DroppedPaths(ctx, chainFetch(without))
			require.NoError(t, err, name)
		} else {
			kept, at := map[string]bool{}, restoredAt{}
			for _, k := range resolvable {
				eff, err := ResolveEffective(ctx, k, chainFetch(without))
				require.NoError(t, err, name)
				for i := range eff.Files {
					if f := &eff.Files[i]; f.S3Key != "" && !gone(eff, f) {
						kept[at.of(eff, f.Path)] = true
					}
				}
			}
			ref.keptAt = kept
			want = ref.droppedFrom(kept, at)
		}
		wantPlan := &PrunePlan{Keep: keep, Prune: prune, keptAt: ref.keptAt}

		got := &PrunePlan{Keep: keep, Prune: prune}
		dropped, err := got.DroppedPathsByEntries(ctx, chainFetch(without), gone)
		require.NoError(t, err, name)
		require.Equal(t, want, dropped, name)
		require.Equal(t, slices.Sorted(maps.Keys(ref.keptAt)), slices.Sorted(maps.Keys(got.keptAt)), name)
		require.Equal(t, wantPlan.UnrecordedDrops(want), got.UnrecordedDrops(dropped), name)
		require.Equal(t, wantPlan.KeepsDeletedFiles(), got.KeepsDeletedFiles(), name)

		members := append([]*Manifest(nil), vs...)
		wantN, n := 0, len(members)-1
		if p, err := PlanKeepLast(ctx, members, n, chainFetch(all)); err == nil && len(p.Prune) == 1 && p.Prune[0] == target {
			wantN = n
		}
		require.Equal(t, wantN, KeepLastOf(ctx, members, target, chainFetch(all)), name)

		switch {
		case other != nil && len(dropped) > 0 && target != vs[0]:
			counts["drops, with a chain into another dataset"]++
		case len(dropped) > 0 && len(resolvable) < len(keep):
			counts["drops, with a version that no longer resolves"]++
		case len(dropped) > 0:
			counts["drops"]++
		default:
			counts["drops nothing"]++
		}
		if wantN > 0 {
			counts["a --keep-last"]++
		}
		if len(got.UnrecordedDrops(dropped)) < len(dropped) {
			counts["a drop recorded deleted"]++
		}
	}
	t.Logf("cases: %v", counts)
	for _, c := range []string{"drops", "drops, with a version that no longer resolves", "drops nothing", "a --keep-last",
		"a drop recorded deleted", "drops, with a chain into another dataset"} {
		assert.Positive(t, counts[c], "no trial %s", c)
	}
}

// TestDroppedPathsByEntries_AChainIntoAnotherDatasetIsMerged pins #1891
// review round 2: a kept version whose chain reaches a version that isn't
// kept, one recorded before #521 that dataset prune counts in another
// dataset, holds that version's files as its view does, so a tombstone after
// it takes them out. The version that isn't kept keeps nothing of its own.
func TestDroppedPathsByEntries_AChainIntoAnotherDatasetIsMerged(t *testing.T) {
	x0 := &Manifest{UploadID: "x0", SourcePath: "/src",
		Files: []FileEntry{fileEntry("/src/a", "x0a", 1), fileEntry("/src/b", "x0b", 1)}}
	v1 := &Manifest{UploadID: "u1", DatasetID: "u1", VersionOrdinal: 1, PreviousManifestID: "x0", SourcePath: "/src",
		TrackDeletes: tracked(true), Files: []FileEntry{fileEntry("/src/c", "u1c", 1)}, DeletedPaths: []string{"/src/b"}}
	v2 := &Manifest{UploadID: "u2", DatasetID: "u1", VersionOrdinal: 2, SourcePath: "/src", TrackDeletes: tracked(true),
		Files: []FileEntry{fileEntry("/src/a", "u2a", 1), fileEntry("/src/b", "u2b", 1), fileEntry("/src/c", "u2c", 1)}}
	plan := &PrunePlan{Keep: []*Manifest{v1}, Prune: []*Manifest{v2}}
	dropped, err := plan.DroppedPathsByEntries(context.Background(), chainFetch(map[string]*Manifest{"x0": x0, "u1": v1}), nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"/src/b"}, dropped, "u1's view holds x0's a and its own c, and x0's b is deleted")
}
