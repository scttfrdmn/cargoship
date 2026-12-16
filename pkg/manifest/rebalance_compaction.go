package manifest

import (
	"context"
	"sort"
	"time"
)

// MemberRebalanceCheck is what a compaction found, before it merged them,
// of the files a balance of a release from v0.31.0 to v0.51.1 moved in one
// version of the chain, as stored (#1940 design, §6). Each such entry is
// judged by the order of the balance and the compaction (rule 3), then by
// its chunk's mark, as CheckRebalancedFiles judges it; no chunk's data is
// read, so what those don't clear is left.
type MemberRebalanceCheck struct {
	marked     bool              // the version carries a RebalanceCheck
	unresolved map[string]bool   // that check's Unresolved paths
	cleared    map[entryKey]bool // the entries the order or the mark cleared
	// accepted are the entries whose order can't be told that the operator
	// accepted as they are (RebalanceCheckResult.MemberCheck, #2432).
	accepted map[entryKey]bool
}

// CheckMemberRebalanced checks m, a version of a chain as stored, for a
// compaction that merges it (CompactionRebalanceCheck). bucket and
// readPrefix are where m is read from.
func CheckMemberRebalanced(ctx context.Context, c RebalanceCheckClient, m *Manifest, bucket, readPrefix string) (*MemberRebalanceCheck, error) {
	mc := &MemberRebalanceCheck{cleared: map[entryKey]bool{}}
	if m.RebalanceCheck != nil {
		mc.marked = true
		mc.unresolved = make(map[string]bool, len(m.RebalanceCheck.Unresolved))
		for _, p := range m.RebalanceCheck.Unresolved {
			mc.unresolved[p] = true
		}
		return mc, nil
	}
	ck := &rebalanceChecker{c: c, m: m, bucket: bucket, readPrefix: readPrefix, keys: NewObjectKeys(m, readPrefix),
		backups: map[string]*backupInfo{}, marks: map[string]bool{}}
	for i := range m.Files {
		f := &m.Files[i]
		if !unrecordedMove(m, f) {
			continue
		}
		v, err := ck.order(ctx, f)
		if err != nil {
			return nil, err
		}
		if v != orderClean {
			marked, err := ck.marked(ctx, f.S3Key)
			if err != nil {
				return nil, err
			}
			if !marked {
				continue // left: the merge isn't marked if it keeps this entry
			}
		}
		mc.cleared[entryKeyOf(f)] = true
	}
	return mc, nil
}

// CompactionRebalanceCheck is the RebalanceCheck of merged, MergeChain's
// merge of a chain, given checks, CheckMemberRebalanced's of each version of
// the chain as stored, by its index there (#1940 design, §6). A check of
// balanced files vouches only for the manifest it marks, so MergeChain marks
// none. A compaction can vouch for its merge: each entry the merge keeps is
// a version's, and that version's own manifest, ID and backup are at hand
// then. So merged is marked when every entry it keeps that a balance before
// v0.52.0 moved, and recorded no origin for, is one its version's check
// cleared, or is in a version marked checked, or one the operator accepted
// (RebalanceCheckResult.MemberCheck, #2432). The paths that version's mark
// records as unresolved are recorded again, of the entries the merge keeps,
// and so are those of the entries accepted, so verify --deep reports them.
//
// It is nil, and merged isn't marked, when an entry is left that no check
// cleared, or when no such entry is kept: a merge with none has nothing a
// mark would spare a check of.
func CompactionRebalanceCheck(merged *Manifest, checks []*MemberRebalanceCheck, now time.Time, version string) *RebalanceCheck {
	var unresolved []string
	kept := false
	for i := range merged.Files {
		f := &merged.Files[i]
		if !unrecordedMove(merged, f) {
			continue
		}
		kept = true
		if f.chainDepth < 0 || f.chainDepth >= len(checks) || checks[f.chainDepth] == nil {
			return nil
		}
		switch mc := checks[f.chainDepth]; {
		case mc.marked:
			if mc.unresolved[f.Path] {
				unresolved = append(unresolved, f.Path)
			}
		case mc.cleared[entryKeyOf(f)]:
		case mc.accepted[entryKeyOf(f)]:
			unresolved = append(unresolved, f.Path)
		default:
			return nil
		}
	}
	if !kept {
		return nil
	}
	return &RebalanceCheck{CheckedAt: now.UTC(), CargoshipVersion: version, Unresolved: sortedUnique(unresolved)}
}

// UnrecordedAccepted returns the paths of the entries of merged, MergeChain's
// merge of a chain, that checks, by each version's index in the chain,
// accepted as unresolved (RebalanceCheckResult.MemberCheck), and that
// merged's mark doesn't record, sorted, each once. A compaction records
// them in its mark, which CompactionRebalanceCheck doesn't give when
// another entry is left that no check cleared; the merge would then read
// them as clean, so the compaction refuses (#2432 re-review, item 4).
func UnrecordedAccepted(merged *Manifest, checks []*MemberRebalanceCheck) []string {
	recorded := map[string]bool{}
	if merged.RebalanceCheck != nil {
		for _, p := range merged.RebalanceCheck.Unresolved {
			recorded[p] = true
		}
	}
	var paths []string
	for i := range merged.Files {
		f := &merged.Files[i]
		if !unrecordedMove(merged, f) || f.chainDepth < 0 || f.chainDepth >= len(checks) || checks[f.chainDepth] == nil {
			continue
		}
		if mc := checks[f.chainDepth]; !mc.marked && mc.accepted[entryKeyOf(f)] && !recorded[f.Path] {
			paths = append(paths, f.Path)
		}
	}
	return sortedUnique(paths)
}

// unrecordedMove reports whether f, an entry of m, is one a balance before
// v0.52.0 moved: it names a rebalance chunk and records no origin
// (CheckRebalancedFiles).
func unrecordedMove(m *Manifest, f *FileEntry) bool {
	return f.RebalancedFrom == "" && IsRebalanceChunkKey(m.Prefix, m.Bucket, f.S3Key)
}

// sortedUnique is ps sorted, each once; nil when ps is empty.
func sortedUnique(ps []string) []string {
	if len(ps) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(ps))
	var out []string
	for _, p := range ps {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}
