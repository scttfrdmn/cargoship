package manifest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCheckRebalancedFiles_NamesTheArchivedChunksItNeeds pins #2432 review
// finding 1: a file whose content check an archived chunk blocked names that
// chunk, as stored, so prune and delete can say to restore it.
func TestCheckRebalancedFiles_NamesTheArchivedChunksItNeeds(t *testing.T) {
	for _, tc := range []struct {
		name    string
		archive string
		backup  bool
		unknown bool // OrderUnknown, else Unresolved
	}{
		{name: "order unknown, its original archived", archive: v2Chunk, unknown: true},
		{name: "order unknown, its own chunk archived", archive: v2Rebal, unknown: true},
		{name: "at risk, its original archived", archive: v2Chunk, backup: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCheckStore()
			storeChunks(t, s, v2Rebal, aV1)
			s.archived["p/"+tc.archive] = true
			if tc.backup {
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
			}
			r, err := CheckRebalancedFiles(context.Background(), s, compacted(v2Rebal, compactedAt.Add(time.Hour)), "b", "p")
			require.NoError(t, err)
			files := r.Unresolved
			if tc.unknown {
				files = r.OrderUnknown
			}
			require.Len(t, files, 1, "%+v", r)
			assert.Equal(t, []string{"p/" + tc.archive}, files[0].Archived)
		})
	}
}

// TestRebalanceCheckResult_MemberCheck pins how prune carries what its guard
// found into the compaction's mark (#2432 review finding 1). Accepted with
// --accept-unresolved, a file whose order can't be told is recorded in the
// merge's rebalance_check.unresolved, so verify --deep keeps reporting it;
// not accepted, the merge isn't marked. A file the guard vouched for by its
// content clears the merge's entry, which §6's own check, reading no chunk's
// data, can't. A version marked checked is that mark's.
func TestRebalanceCheckResult_MemberCheck(t *testing.T) {
	at := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	merge := func(t *testing.T, v2 *Manifest, mc *MemberRebalanceCheck) *RebalanceCheck {
		t.Helper()
		v3 := v3Of(false)
		c3, err := CheckMemberRebalanced(context.Background(), newCheckStore(), v3, "b", "p")
		require.NoError(t, err)
		return CompactionRebalanceCheck(MergeChain([]*Manifest{v3, v2}), []*MemberRebalanceCheck{c3, mc}, at, "0.54.0")
	}

	t.Run("order unknown", func(t *testing.T) {
		s := newCheckStore()
		storeChunks(t, s, v2Rebal, aV2)
		delete(s.objects, "p/"+v2Chunk)
		v2 := compacted(v2Rebal, compactedAt.Add(time.Hour))
		r, err := CheckRebalancedFiles(context.Background(), s, v2, "b", "p")
		require.NoError(t, err)
		require.Len(t, r.OrderUnknown, 1)
		assert.Nil(t, merge(t, v2, r.MemberCheck(false, false)), "not accepted: no mark")
		assert.Equal(t, &RebalanceCheck{CheckedAt: at, CargoshipVersion: "0.54.0", Unresolved: []string{"a.txt"}},
			merge(t, v2, r.MemberCheck(true, false)), "accepted: recorded as unresolved")
	})

	// #2432 re-review, item 1: prune accepts a copy's failing file too, as
	// balance --repair refuses to repair a copy.
	t.Run("misbalanced, in a copy", func(t *testing.T) {
		s := newCheckStore()
		storeChunks(t, s, v2Rebal, aV1)
		storeBackup(t, s, backupV2, plainV2(false), compactedAt)
		v2 := compacted(v2Rebal, compactedAt.Add(time.Hour))
		r, err := CheckRebalancedFiles(context.Background(), s, v2, "b", "p")
		require.NoError(t, err)
		require.Len(t, r.Misbalanced, 1)
		assert.Nil(t, merge(t, v2, r.MemberCheck(true, false)), "--accept-unresolved alone doesn't accept a failing file")
		assert.Nil(t, merge(t, v2, r.MemberCheck(false, true)), "nor does a copy without it")
		assert.Equal(t, &RebalanceCheck{CheckedAt: at, CargoshipVersion: "0.54.0", Unresolved: []string{"a.txt"}},
			merge(t, v2, r.MemberCheck(true, true)), "accepted in a copy: recorded as unresolved")
	})

	t.Run("vouched for by its content", func(t *testing.T) {
		s := newCheckStore()
		storeChunks(t, s, v2Rebal, aV2)
		v2 := compacted(v2Rebal, compactedAt.Add(time.Hour))
		sum := sha256.Sum256([]byte(aV2))
		v2.Files[0].Checksum = hex.EncodeToString(sum[:])
		v2.ChecksumAlgorithm = ChecksumAlgorithmSHA256
		r, err := CheckRebalancedFiles(context.Background(), s, v2, "b", "p")
		require.NoError(t, err)
		require.Equal(t, 1, r.ByContent, "%+v", r)
		mc, err := CheckMemberRebalanced(context.Background(), s, v2, "b", "p")
		require.NoError(t, err)
		assert.Nil(t, merge(t, v2, mc), "§6's own check reads no chunk")
		assert.Equal(t, &RebalanceCheck{CheckedAt: at, CargoshipVersion: "0.54.0"}, merge(t, v2, r.MemberCheck(false, false)))
	})

	t.Run("marked checked", func(t *testing.T) {
		v2 := compacted(v2Rebal, compactedAt.Add(time.Hour))
		v2.RebalanceCheck = &RebalanceCheck{CheckedAt: at, CargoshipVersion: "0.53.0", Unresolved: []string{"a.txt"}}
		s := newCheckStore()
		r, err := CheckRebalancedFiles(context.Background(), s, v2, "b", "p")
		require.NoError(t, err)
		assert.Equal(t, "0.53.0", r.CheckedBy)
		assert.Equal(t, []string{"a.txt"}, r.Accepted, "the paths the mark accepted")
		assert.Empty(t, s.gets)
		assert.Equal(t, &RebalanceCheck{CheckedAt: at, CargoshipVersion: "0.54.0", Unresolved: []string{"a.txt"}},
			merge(t, v2, r.MemberCheck(false, false)))
	})
}

// TestUnrecordedAccepted pins #2432 re-review, item 4: the files a
// compaction's checks accepted that its merge's mark doesn't record are
// found, so the compaction can refuse a merge that would read them as clean.
func TestUnrecordedAccepted(t *testing.T) {
	at := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	s := newCheckStore()
	storeChunks(t, s, v2Rebal, aV2)
	delete(s.objects, "p/"+v2Chunk)
	v2 := compacted(v2Rebal, compactedAt.Add(time.Hour))
	r, err := CheckRebalancedFiles(context.Background(), s, v2, "b", "p")
	require.NoError(t, err)
	require.Len(t, r.OrderUnknown, 1)
	accepted := []*MemberRebalanceCheck{nil, r.MemberCheck(true, false)}

	merged := MergeChain([]*Manifest{v3Of(false), v2})
	assert.Equal(t, []string{"a.txt"}, UnrecordedAccepted(merged, accepted), "no mark records them")
	merged.RebalanceCheck = CompactionRebalanceCheck(merged, accepted, at, "0.54.0")
	require.NotNil(t, merged.RebalanceCheck)
	assert.Empty(t, UnrecordedAccepted(merged, accepted), "the mark records them")
	merged.RebalanceCheck = &RebalanceCheck{CheckedAt: at, CargoshipVersion: "0.54.0"}
	assert.Equal(t, []string{"a.txt"}, UnrecordedAccepted(merged, accepted), "a mark that doesn't")

	merged = MergeChain([]*Manifest{v3Of(false), v2})
	assert.Empty(t, UnrecordedAccepted(merged, []*MemberRebalanceCheck{nil, r.MemberCheck(false, false)}), "none accepted")
	assert.Empty(t, UnrecordedAccepted(merged, nil), "no checks")
	assert.Empty(t, UnrecordedAccepted(merged, []*MemberRebalanceCheck{nil, nil}), "nor by a version not checked")
}

// TestCheckRebalancedFilesUnder pins #2432 review finding 3's check of a
// version a prune keeps: only the entries a balance of a version it removes
// moved, whose original chunks it deletes, are checked.
func TestCheckRebalancedFilesUnder(t *testing.T) {
	s := newCheckStore()
	storeChunks(t, s, v2Rebal, aV1)
	storeBackup(t, s, backupV2, plainV2(false), compactedAt)
	m := compacted(v2Rebal, compactedAt.Add(time.Hour))

	r, err := CheckRebalancedFilesUnder(context.Background(), s, m, "b", "p", []string{"v1"})
	require.NoError(t, err)
	assert.Zero(t, r.Unrecorded, "a.txt was moved by a balance of v2")
	assert.Empty(t, s.heads, "nothing is read")
	assert.Empty(t, s.gets, "nothing is read")

	r, err = CheckRebalancedFilesUnder(context.Background(), s, m, "b", "p", []string{"v1", "v2"})
	require.NoError(t, err)
	assert.Equal(t, 1, r.Unrecorded)
	require.Len(t, r.Misbalanced, 1)
	assert.Equal(t, "a.txt", r.Misbalanced[0].Path)
}
