package manifest

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The chain: v3, an incremental version of v2 (compacted or plain, from the
// fixture of TestCheckRebalancedFiles), on v1.
const (
	v3Chunk = "uploads/v3/shard-0/chunk-0.tar"
	v3Rebal = "uploads/v3/shard-1/chunk-rebalance-9.tar"
	cV3     = "cargoship-test 1940 c as v3 stored it\n"
)

var v3Time = time.Date(2026, 6, 20, 0, 0, 0, 0, time.UTC)

// v3Of is v3: c.txt changed, and with balancedA, a.txt changed too and
// moved, while v3 was plain, into its own rebalance chunk, with no origin
// recorded.
func v3Of(balancedA bool) *Manifest {
	m := &Manifest{Version: ManifestVersion, UploadID: "v3", PreviousManifestID: "v2", Bucket: "b", Prefix: "p",
		Chunks: []ChunkEntry{{ID: 0, S3Key: v3Chunk, FilePaths: []string{"c.txt"}}},
		Files:  []FileEntry{{Path: "c.txt", Size: int64(len(cV3)), ModTime: v3Time, S3Key: v3Chunk}}}
	if balancedA {
		m.Chunks = append(m.Chunks, ChunkEntry{ID: 9, ShardID: 1, S3Key: v3Rebal, FilePaths: []string{"a.txt"}})
		m.Files = append(m.Files, FileEntry{Path: "a.txt", Size: int64(len(aV2)), ModTime: v3Time, S3Key: v3Rebal, ShardID: 1, ChunkID: 9})
	}
	return m
}

// v1Of is v1, the chain's root.
func v1Of() *Manifest {
	return &Manifest{Version: ManifestVersion, UploadID: "v1", Bucket: "b", Prefix: "p",
		Chunks: []ChunkEntry{{ID: 0, S3Key: v1Chunk, FilePaths: []string{"a.txt", "c.txt"}}},
		Files: []FileEntry{{Path: "a.txt", Size: int64(len(aV1)), ModTime: v1Time, S3Key: v1Chunk},
			{Path: "c.txt", Size: int64(len(cBody)), ModTime: v1Time, S3Key: v1Chunk}}}
}

// TestCompactionRebalanceCheck pins §6 of #1940's design: a compaction of
// v0.52.0 or later judges each version of the chain as stored, before it
// merges them, by the order of its balance and its compaction and by its
// chunks' mark, and marks the merge checked when every entry the merge
// keeps that a balance before v0.52.0 moved is one its version's check
// cleared, or is in a version marked checked. Before, a merge was never
// marked, so verify --deep checked every such entry of each compaction again,
// and one it could no longer order (its backup beside a merged member gone)
// read as clean by §5.2's residual.
func TestCompactionRebalanceCheck(t *testing.T) {
	for _, tc := range []struct {
		name       string
		chain      func(t *testing.T, s *checkStore) []*Manifest
		marked     bool
		unresolved []string
	}{
		{
			name: "a version balanced while plain: cleared by its order, so the merge is marked",
			chain: func(t *testing.T, s *checkStore) []*Manifest {
				v2 := plainV2(true)
				v2.PreviousManifestID = "v1"
				return []*Manifest{v2, v1Of()}
			},
			marked: true,
		},
		{
			name: "a member compacted, then balanced, the merge keeps: at risk, so the merge isn't marked",
			chain: func(t *testing.T, s *checkStore) []*Manifest {
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				return []*Manifest{v3Of(false), compacted(v2Rebal, compactedAt.Add(time.Hour))}
			},
		},
		{
			name: "a member's entry at risk that the merge doesn't keep: the merge is marked",
			chain: func(t *testing.T, s *checkStore) []*Manifest {
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				return []*Manifest{v3Of(true), compacted(v2Rebal, compactedAt.Add(time.Hour))}
			},
			marked: true,
		},
		{
			name: "a member compacted, then balanced by v0.52.0: cleared by its chunk's mark",
			chain: func(t *testing.T, s *checkStore) []*Manifest {
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				s.put("p/"+v2Rebal, nil, compactedAt.Add(time.Hour))
				s.meta["p/"+v2Rebal] = map[string]string{RebalanceChunkMetaKey: RebalanceChunkByKey}
				return []*Manifest{v3Of(false), compacted(v2Rebal, compactedAt.Add(time.Hour))}
			},
			marked: true,
		},
		{
			name: "a member compacted, then balanced, its backup gone: order unknown, so the merge isn't marked",
			chain: func(t *testing.T, s *checkStore) []*Manifest {
				return []*Manifest{v3Of(false), compacted(v2Rebal, compactedAt.Add(time.Hour))}
			},
		},
		{
			name: "a member balanced while plain, then compacted: its backup names R, so the merge is marked",
			chain: func(t *testing.T, s *checkStore) []*Manifest {
				storeBackup(t, s, backupV2, plainV2(true), compactedAt)
				return []*Manifest{v3Of(false), compacted(v2Rebal, compactedAt.Add(-time.Hour))}
			},
			marked: true,
		},
		// #2065 review: a backup a lifecycle rule archived can't be read, so
		// it clears nothing, though it would name R: order unknown, and the
		// merge isn't marked, alone or beside a backup that names R.
		{
			name: "a member balanced while plain, then compacted, its backup archived: the merge isn't marked",
			chain: func(t *testing.T, s *checkStore) []*Manifest {
				storeBackup(t, s, backupV2, plainV2(true), compactedAt)
				s.archived[backupV2] = true
				return []*Manifest{v3Of(false), compacted(v2Rebal, compactedAt.Add(-time.Hour))}
			},
		},
		{
			name: "of a member's two backups, one archived: the plain one naming R doesn't clear it, so the merge isn't marked",
			chain: func(t *testing.T, s *checkStore) []*Manifest {
				storeBackup(t, s, legacyBackupV2, plainV2(true), compactedAt.Add(-48*time.Hour))
				storeBackup(t, s, backupV2, plainV2(true), compactedAt)
				s.archived[backupV2] = true
				return []*Manifest{v3Of(false), compacted(v2Rebal, compactedAt.Add(-time.Hour))}
			},
		},
		{
			name: "a member marked checked: the unresolved paths of it the merge keeps are recorded again",
			chain: func(t *testing.T, s *checkStore) []*Manifest {
				v2 := compacted(v2Rebal, compactedAt.Add(time.Hour))
				v2.RebalanceCheck = &RebalanceCheck{CheckedAt: compactedAt, CargoshipVersion: "0.52.0", Unresolved: []string{"a.txt"}}
				return []*Manifest{v3Of(false), v2}
			},
			marked: true, unresolved: []string{"a.txt"},
		},
		{
			name: "a member marked checked with nothing unresolved: the entry the merge keeps is cleared",
			chain: func(t *testing.T, s *checkStore) []*Manifest {
				v2 := compacted(v2Rebal, compactedAt.Add(time.Hour))
				v2.RebalanceCheck = &RebalanceCheck{CheckedAt: compactedAt, CargoshipVersion: "0.52.0"}
				return []*Manifest{v3Of(false), v2}
			},
			marked: true,
		},
		{
			name: "a member marked checked: an unresolved path of it the merge doesn't keep isn't",
			chain: func(t *testing.T, s *checkStore) []*Manifest {
				v2 := compacted(v2Rebal, compactedAt.Add(time.Hour))
				v2.RebalanceCheck = &RebalanceCheck{CheckedAt: compactedAt, CargoshipVersion: "0.52.0", Unresolved: []string{"a.txt"}}
				return []*Manifest{v3Of(true), v2}
			},
			marked: true,
		},
		{
			name: "no entry a balance moved is kept: nothing to spare a check of, so the merge isn't marked",
			chain: func(t *testing.T, s *checkStore) []*Manifest {
				v2 := plainV2(false)
				v2.PreviousManifestID = "v1"
				return []*Manifest{v2, v1Of()}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCheckStore()
			chain := tc.chain(t, s)
			checks := make([]*MemberRebalanceCheck, len(chain))
			for i, m := range chain {
				var err error
				checks[i], err = CheckMemberRebalanced(context.Background(), s, m, "b", "p")
				require.NoError(t, err)
			}
			for _, k := range s.gets {
				assert.True(t, strings.HasSuffix(k, CompactionBackupSuffix), "no chunk's data is read: %s", k)
			}
			at := time.Date(2026, 12, 8, 9, 0, 0, 0, time.FixedZone("PST", -8*3600))
			got := CompactionRebalanceCheck(MergeChain(chain), checks, at, "0.52.0")
			if !tc.marked {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.Equal(t, &RebalanceCheck{CheckedAt: at.UTC(), CargoshipVersion: "0.52.0", Unresolved: tc.unresolved}, got)
		})
	}
}

// TestCompactionRebalanceCheck_ACheckThatFailedIsNoMark: a version whose
// check couldn't run has no check, and the merge of its entries isn't
// marked; the check's error names what it couldn't read.
func TestCompactionRebalanceCheck_ACheckThatFailedIsNoMark(t *testing.T) {
	s := newCheckStore()
	s.failHead[backupV2] = &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	chain := []*Manifest{v3Of(false), compacted(v2Rebal, compactedAt.Add(time.Hour))}
	_, err := CheckMemberRebalanced(context.Background(), s, chain[1], "b", "p")
	require.ErrorContains(t, err, backupV2)
	v3, err := CheckMemberRebalanced(context.Background(), s, chain[0], "b", "p")
	require.NoError(t, err)
	assert.Nil(t, CompactionRebalanceCheck(MergeChain(chain), []*MemberRebalanceCheck{v3, nil}, time.Now(), "0.52.0"))
	assert.Nil(t, CompactionRebalanceCheck(MergeChain(chain), nil, time.Now(), "0.52.0"))
}
