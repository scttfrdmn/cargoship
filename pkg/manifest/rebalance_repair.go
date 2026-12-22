package manifest

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

// RebalanceRepairOptions are how RepairRebalancedFiles marks a manifest.
type RebalanceRepairOptions struct {
	// AcceptUnresolved marks the manifest checked although some moved files
	// can be neither vouched for nor repaired, recording their paths in
	// RebalanceCheck.Unresolved.
	AcceptUnresolved bool
	// Version is the release that runs the repair, recorded as
	// RebalanceCheck.CargoshipVersion.
	Version string
	// Now is when it runs, recorded as RebalanceCheck.CheckedAt.
	Now time.Time
}

// RepairedFile is a moved file a repair points back at its original chunk
// (#1940).
type RepairedFile struct {
	// Path is the file's path in the dataset.
	Path string `json:"path"`
	// PartIndex is the part of a split file, 0 for a whole file.
	PartIndex int `json:"part_index,omitempty"`
	// Key is the rebalance chunk its entry named, as the manifest records it.
	Key string `json:"key"`
	// Original is the chunk its entry names now, as the manifest records it.
	Original string `json:"original"`
	// ChunkID, ShardID and ArchiveOffset are the original chunk's ID and
	// shard, and where the file's data starts in its tar stream.
	ChunkID       int   `json:"chunk_id"`
	ShardID       int   `json:"shard_id"`
	ArchiveOffset int64 `json:"archive_offset"`
}

// RebalanceRepairResult is what RepairRebalancedFiles found in a manifest,
// and what it changed.
type RebalanceRepairResult struct {
	RebalanceCheckResult
	// Repaired are the Misbalanced files it pointed back at their original
	// chunk.
	Repaired []RepairedFile `json:"repaired,omitempty"`
	// Unrepaired are the Misbalanced files no stored chunk of the manifest
	// holds as their entry records them, or, with no per-file checksum, whose
	// rebalance chunk holds no other version's copy of them.
	Unrepaired []MovedFile `json:"unrepaired,omitempty"`
	// Origins counts the files their content vouched for whose entry now
	// records the original chunk that holds the same bytes (RebalancedFrom).
	Origins int `json:"origins_recorded"`
	// Marked is whether the manifest is now marked checked (RebalanceCheck).
	Marked bool `json:"marked"`
	// Accepted are the paths the mark records as unresolved.
	Accepted []string `json:"accepted,omitempty"`
	// ShardStatsKept says, of a repair that repaired files of a manifest with
	// entries whose upload can't be told from their keys
	// (UnattributedEntries), why it kept the shard statistics the manifest
	// records rather than recount them (DescribeUnattributed). "" when it
	// recounted them, or repaired nothing.
	ShardStatsKept string `json:"shard_stats_kept,omitempty"`
	// ShardStatsMoved are how the statistics it kept count each repaired
	// file now, when ShardStatsKept: moved from the shard its entry named
	// to the one it names, as a recount counts it.
	ShardStatsMoved []ShardStatsMove `json:"shard_stats_moved,omitempty"`
}

// ShardStatsMove is how a repair moved a repaired file in the shard
// statistics it kept (RebalanceRepairResult.ShardStatsKept).
type ShardStatsMove struct {
	// Path is the file's path in the dataset, and PartIndex its part, 0 for
	// a whole file.
	Path      string `json:"path"`
	PartIndex int    `json:"part_index,omitempty"`
	// Size is its size, moved in UncompressedSize.
	Size int64 `json:"size"`
	// From is the shard the statistics counted it in, and To the one they
	// count it in now. -1 is none: a chunk whose key names another upload,
	// such as another version's, is in no shard of it (RecomputeShardStats).
	// One whose key names no upload is in the shard its entry records, as
	// the statistics kept count it (#2665 review, round 6).
	From int `json:"from_shard"`
	To   int `json:"to_shard"`
}

// Changed reports whether the repair changed the manifest.
func (r *RebalanceRepairResult) Changed() bool {
	return len(r.Repaired) > 0 || r.Origins > 0 || r.Marked
}

// RepairRebalancedFiles checks m's files that a balance of a release from
// v0.31.0 to v0.51.1 moved, as CheckRebalancedFiles does, and repairs m in
// place (#1940):
//
//   - Each Misbalanced file is pointed back at its original chunk: the chunk
//     of m, not a rebalance one, that holds it under its name with the bytes
//     its per-file checksum (or a duplicate's hash) records, or, with none,
//     with its size and mtime (to the second). Its entry takes that chunk's
//     key, ID and shard, and the offset of its data there, so a restore reads
//     its own bytes, and its own header and mode, again. No data object is
//     written. A file no such chunk holds is Unrepaired. So is one with no
//     checksum whose rebalance chunk doesn't provably hold another version's
//     bytes (holdsAnotherVersion): its size and mtime can be another
//     version's, stored in the same second, once its own chunk is gone.
//   - Each file its content vouched for records, as RebalancedFrom, the
//     original chunk that holds the same bytes, when there is one, so it
//     isn't checked again.
//   - Once every moved file is cleared (by its order, its chunk's mark or its
//     content) or repaired, m is marked checked (RebalanceCheck), by
//     opts.Version at opts.Now. With opts.AcceptUnresolved it is marked with
//     the rest (Unrepaired, Unresolved and OrderUnknown), whose paths the
//     mark records as unresolved.
//
// The rebalance chunk a repaired entry named stays listed, so prune and
// delete reclaim it, and the shard statistics are recomputed, unless m has
// an entry whose upload can't be told from its key (UnattributedEntries):
// then they are kept as m records them (ShardStatsKept), with each repaired
// file moved in them from the shard it was in to the one it is in now
// (ShardStatsMoved). A manifest already marked, or with no file such a
// balance moved, is left as it is. The caller stores m when the result
// Changed.
func RepairRebalancedFiles(ctx context.Context, c RebalanceCheckClient, m *Manifest, bucket, readPrefix string,
	opts RebalanceRepairOptions) (*RebalanceRepairResult, error) {
	ck := newRebalanceChecker(c, m, bucket, readPrefix, true)
	checked, left, err := ck.check(ctx)
	if err != nil {
		return nil, err
	}
	r := &RebalanceRepairResult{RebalanceCheckResult: *checked}
	if r.CheckedBy != "" || r.Unrecorded == 0 {
		return r, nil
	}
	// The review of #2665, round 4, finding 4: whose each entry is, and so
	// whether the shard statistics can be recounted, is judged as m was
	// read, before the repair points an entry at another chunk. A repair
	// points one only at a chunk m lists, which EntryOwners judged already.
	owners := NewEntryOwners(m)
	unattributed, unattributedKeys := owners.unattributedEntries()
	var rest []string
	var repointed []repointedEntry
	for _, p := range left {
		f := p.f
		switch {
		case p.vouched:
			if key, _, _ := ck.original(f); key != "" {
				f.RebalancedFrom = key
				r.Origins++
			}
		case p.found.misbalanced:
			key, mem, why := ck.original(f)
			// #2063 review round 1, M1: with no checksum, the original is the
			// one copy listed with f's size and mtime, to the second, which
			// can be another version's once f's own chunk is gone. Only a
			// rebalance chunk that holds another version's bytes shows f was
			// filled from one; R may hold f's own bytes otherwise.
			if key != "" && expectedHash(ck.m, f) == "" {
				if ok, archived := ck.holdsAnotherVersion(f, key); !ok {
					key, why = "", "no per-file checksum, and its rebalance chunk holds no other version's copy of it, so "+
						"its original can't be told from another version stored in the same second"
					if len(archived) > 0 {
						// #2063 review round 2, nit (E4): an archived copy can't be
						// compared, and may be the one R holds.
						why += fmt.Sprintf("; archived, and not restored, so not compared with it: %s. Restore them, then "+
							"run the repair again", strings.Join(archived, ", "))
					}
				}
			}
			if key == "" {
				un := p.found.MovedFile
				un.Why = why
				r.Unrepaired = append(r.Unrepaired, un)
				rest = append(rest, f.Path)
				continue
			}
			c := ck.chunkAt(key)
			r.Repaired = append(r.Repaired, RepairedFile{Path: f.Path, PartIndex: f.PartIndex, Key: f.S3Key, Original: key,
				ChunkID: c.ID, ShardID: c.ShardID, ArchiveOffset: mem.offset})
			repointed = append(repointed, repointedEntry{f: f, key: f.S3Key, shard: f.ShardID})
			f.S3Key, f.ChunkID, f.ShardID, f.ArchiveOffset = key, c.ID, c.ShardID, mem.offset
		default:
			rest = append(rest, f.Path)
		}
	}
	if len(r.Repaired) > 0 {
		// The review of #2665, rounds 2 and 3: a recount counts m's own
		// entries (RecomputeShardStats), and none whose upload can't be told
		// from its key, which only a version that may list another
		// upload's entries, compacted or incremental, can list. It stored
		// statistics that left them out of the shards that hold them, so
		// they are kept as m records them. A balance refuses such a version
		// (pipeline.RebalanceShards), and its analysis counts the files, not
		// the statistics. The repair goes ahead: a repaired entry names its
		// own bytes again, and the version is marked, which prune and delete
		// wait for. Round 2 refused it, before reading anything, whenever it
		// had a moved file to check, though only a repair recounts.
		if unattributed > 0 {
			// Round 4, finding 1: kept as they were, they counted each
			// repaired file in its rebalance chunk's shard still. Each is
			// moved in them as a recount moves it, and the rest are kept.
			r.ShardStatsKept = DescribeUnattributed(unattributed, unattributedKeys)
			r.ShardStatsMoved = moveInShardStats(m, owners, repointed)
		} else {
			m.recomputeShardStats(owners)
		}
	}
	if len(rest) == 0 || opts.AcceptUnresolved {
		r.Accepted = uniqueSorted(rest)
		m.RebalanceCheck = &RebalanceCheck{CheckedAt: opts.Now.UTC(), CargoshipVersion: opts.Version, Unresolved: r.Accepted}
		r.Marked = true
	}
	return r, nil
}

// repointedEntry is an entry a repair pointed back at its original chunk,
// and the key and shard it named before.
type repointedEntry struct {
	f     *FileEntry
	key   string
	shard int
}

// moveInShardStats moves each entry of es, in the shard statistics m
// records, from the shard it named to the one it names now, as a recount
// counts it (RecomputeShardStats): in its shard only when owners tells its
// key is m's own, and not as a duplicate, whose bytes are another file's.
// A count is never taken below zero. It returns the moves it made.
//
// The review of #2665, round 6, finding 2: and in its shard when owners
// can't tell whose its key is (Unattributed), as the statistics kept count
// such an entry, in the shard it records. Such an original took the file
// out of every shard, and the report said its chunk is in no shard of the
// upload.
func moveInShardStats(m *Manifest, owners *EntryOwners, es []repointedEntry) []ShardStatsMove {
	counted := func(key string) bool { return owners.Own(key) || owners.Unattributed(key) }
	shard := func(id int) *ShardEntry {
		for i := range m.Shards {
			if m.Shards[i].ID == id {
				return &m.Shards[i]
			}
		}
		return nil
	}
	var moves []ShardStatsMove
	for _, e := range es {
		f := e.f
		if f.IsDuplicate {
			continue
		}
		mv := ShardStatsMove{Path: f.Path, PartIndex: f.PartIndex, Size: f.Size, From: -1, To: -1}
		if s := shard(e.shard); s != nil && counted(e.key) {
			mv.From = s.ID
		}
		if s := shard(f.ShardID); s != nil && counted(f.S3Key) {
			mv.To = s.ID
		}
		if mv.From == mv.To {
			continue
		}
		if s := shard(mv.From); s != nil {
			s.FileCount = max(s.FileCount-1, 0)
			s.UncompressedSize = max(s.UncompressedSize-f.Size, 0)
		}
		if s := shard(mv.To); s != nil {
			s.FileCount++
			s.UncompressedSize += f.Size
		}
		moves = append(moves, mv)
	}
	return moves
}

// original is the chunk of m, as recorded, that holds f's own bytes, read by
// check: of the candidates, one whose member under f's name has the bytes
// f's checksum records, preferring one with f's mtime too; with no checksum,
// the one with f's size and mtime (to the second), or the first of several
// that hold the same bytes. mem is f's member there. When there is none, why
// says so.
func (ck *rebalanceChecker) original(f *FileEntry) (key string, mem *chunkMember, why string) {
	name, want := memberName(f), expectedHash(ck.m, f)
	var matches, archived []string
	for _, o := range ck.candidates(f) {
		got := ck.chunks[o]
		if got == nil {
			continue
		}
		if got.archived != "" {
			archived = append(archived, o)
			continue
		}
		c := got.members[name]
		if c == nil || !c.read {
			continue
		}
		if want != "" && strings.EqualFold(c.sum, want) || want == "" && sameSecond(c.hdr.ModTime, f.ModTime) {
			matches = append(matches, o)
		}
	}
	if want != "" {
		// Any of them holds its bytes; one with its mtime is the version it
		// was, as sync stores a new one only when the size or mtime changes.
		sort.SliceStable(matches, func(i, j int) bool {
			return ck.sameMtime(matches[i], name, f) && !ck.sameMtime(matches[j], name, f)
		})
	}
	switch {
	case len(matches) == 0 && want != "":
		why = "no stored chunk of the manifest holds it with the bytes its SHA-256 records"
	case len(matches) == 0:
		why = "no stored chunk of the manifest holds it with its size and mtime"
	default:
		// Several hold it only with the bytes its checksum records, or, with
		// none, with the same bytes: vouch reports ones that differ as
		// unresolved, so they don't come here.
		return matches[0], ck.chunks[matches[0]].members[name], ""
	}
	if len(archived) > 0 {
		why += fmt.Sprintf(" that can be read; archived, and not restored: %s. Restore them, then run the repair again",
			strings.Join(archived, ", "))
	}
	return "", nil, why
}

// holdsAnotherVersion reports whether f's rebalance chunk provably holds
// another version's bytes of it (#2063 review round 1, M1): a size other
// than its entry's, or the bytes of a listed copy of it other than orig, the
// original found. An old balance that filled f from another version's chunk
// of the same ID copied that chunk's bytes, and the chunk stays listed
// unless the same balance vacated it. A listed rebalance chunk isn't such a
// copy: a file moved twice can have its own bytes there. When it doesn't,
// archived are the other listed chunks it couldn't compare, as archived and
// not restored (#2063 review round 2, nit).
//
// It proves nothing of orig: with f's own chunk gone, the one copy with f's
// size and mtime can be another version's (#2063 review round 2, R2).
func (ck *rebalanceChecker) holdsAnotherVersion(f *FileEntry, orig string) (ok bool, archived []string) {
	name := memberName(f)
	moved := ck.chunks[f.S3Key].members[name]
	if moved == nil {
		return false, nil
	}
	if !moved.read {
		return true, nil // its size isn't its entry's
	}
	for _, o := range ck.candidates(f) {
		got := ck.chunks[o]
		switch {
		case o == orig || got == nil:
			continue
		case got.archived != "":
			archived = append(archived, o)
			continue
		}
		if c := got.members[name]; c != nil && c.read && c.sum == moved.sum {
			return true, nil
		}
	}
	return false, archived
}

// sameMtime reports whether f's member in the chunk read at key has f's
// mtime, to the second.
func (ck *rebalanceChecker) sameMtime(key, name string, f *FileEntry) bool {
	return sameSecond(ck.chunks[key].members[name].hdr.ModTime, f.ModTime)
}

// chunkAt is m's chunk entry recorded as key.
func (ck *rebalanceChecker) chunkAt(key string) *ChunkEntry {
	for i := range ck.m.Chunks {
		if ck.m.Chunks[i].S3Key == key {
			return &ck.m.Chunks[i]
		}
	}
	return nil
}

// uniqueSorted is paths sorted, each once: a split file's parts share one.
func uniqueSorted(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	sort.Strings(paths)
	out := paths[:1]
	for _, p := range paths[1:] {
		if p != out[len(out)-1] {
			out = append(out, p)
		}
	}
	return out
}
