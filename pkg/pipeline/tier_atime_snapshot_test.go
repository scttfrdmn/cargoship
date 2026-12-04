package pipeline

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
)

// refreshingEstimator reads nothing and sets each sample's access time to now,
// as a read does where the OS updates it (Linux relatime when O_NOATIME isn't
// granted, macOS), so the tests don't depend on how the host mounts its temp dir.
type refreshingEstimator struct {
	t    *testing.T
	read []string
}

func (r *refreshingEstimator) EstimateCompressionRatio(p string) (float64, error) {
	r.t.Helper()
	info, err := os.Stat(p)
	require.NoError(r.t, err)
	require.NoError(r.t, os.Chtimes(p, time.Now(), info.ModTime()))
	r.read = append(r.read, p)
	return 0.5, nil
}

// scanTiers runs the scanner over root with the tier-aware chunker and sel, and
// returns the tier each file's chunk was assigned, by file name.
func scanTiers(t *testing.T, root string, sel *StorageTierSelector) map[string]types.StorageClass {
	t.Helper()
	out := make(chan *Job, 10)
	s, err := NewScannerStage(&ScannerConfig{RootPath: root, Workers: 1,
		TierSelector: sel, TierChunkingStrategy: "tier-aware"}, out, nil)
	require.NoError(t, err)
	require.NoError(t, s.Start(context.Background()))
	got := map[string]types.StorageClass{}
	for job := range out {
		for _, f := range job.Chunk.Files {
			got[path.Base(f.Path)] = job.Chunk.PreAssignedTier
		}
	}
	require.NoError(t, s.Stop())
	require.NoError(t, s.Error())
	return got
}

// TestShardEstimateAccessTimesTierTheScan pins #1539 below the CLI: the shard
// estimate reads its samples before the scan, and where the read updates the
// access time the scan saw every sample as just accessed. The estimate takes
// each sample's access time before reading it, and with those as the
// selector's PriorAccessTimes the scan tiers each file from its age. Without
// them (as before the fix) both files are tiered STANDARD, which shows the
// simulated refresh took.
func TestShardEstimateAccessTimesTierTheScan(t *testing.T) {
	root := t.TempDir()
	ages := map[string]time.Duration{"stale.bin": 400 * 24 * time.Hour, "hot.txt": time.Hour}
	for name, age := range ages {
		p := filepath.Join(root, name)
		require.NoError(t, os.WriteFile(p, []byte("cargoship-test atime snapshot "+name), 0o600))
		at := time.Now().Add(-age)
		require.NoError(t, os.Chtimes(p, at, at))
	}

	asc := NewAdaptiveShardCalculator()
	est := &refreshingEstimator{t: t}
	asc.newEstimator = func() (sampleEstimator, error) { return est, nil }
	res, err := asc.CalculateOptimalShardCount(context.Background(), root)
	require.NoError(t, err)
	require.Len(t, est.read, 2, "the estimate samples both files")
	require.Len(t, res.AccessTimes, 2)
	for name, age := range ages {
		at, ok := res.AccessTimes[filepath.Join(root, name)]
		require.True(t, ok, name)
		assert.WithinDuration(t, time.Now().Add(-age), at, time.Minute, "%s: its access time before the read", name)
	}

	for _, tc := range []struct {
		name  string
		prior AccessTimes
		want  map[string]types.StorageClass
	}{
		{"with the estimate's access times", res.AccessTimes,
			map[string]types.StorageClass{"stale.bin": types.StorageClassDeepArchive, "hot.txt": types.StorageClassStandard}},
		{"without them", nil,
			map[string]types.StorageClass{"stale.bin": types.StorageClassStandard, "hot.txt": types.StorageClassStandard}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sel := NewStorageTierSelector(true, types.StorageClassStandard)
			sel.PriorAccessTimes = tc.prior
			assert.Equal(t, tc.want, scanTiers(t, root, sel))
		})
	}
}

// TestPriorAccessTime covers the lookup the scan makes for every file.
func TestPriorAccessTime(t *testing.T) {
	at := time.Now().Add(-48 * time.Hour)
	sel := &StorageTierSelector{PriorAccessTimes: AccessTimes{filepath.Clean("/src/a.txt"): at}}
	got, ok := sel.PriorAccessTime("/src/./a.txt")
	assert.True(t, ok, "the path is cleaned as the walk's would be")
	assert.True(t, got.Equal(at))
	_, ok = sel.PriorAccessTime("/src/b.txt")
	assert.False(t, ok)
	var none *StorageTierSelector
	_, ok = none.PriorAccessTime("/src/a.txt")
	assert.False(t, ok, "no selector, no prior access times")
}

// TestTierAwareChunker_StoredTier pins the chunker's half of #1516: a file a
// resumed upload already stored is grouped in the class it was stored in, not
// by its access time now, which the interrupted run's read can have updated.
func TestTierAwareChunker_StoredTier(t *testing.T) {
	sel := NewStorageTierSelector(true, types.StorageClassStandard)
	now := time.Now().Format(time.RFC3339)
	files := []chunking.File{
		{Path: "/src/stored.dat", Size: 10, ModTime: time.Now(),
			Metadata: map[string]string{"atime": now, chunking.StoredTierKey: string(types.StorageClassDeepArchive)}},
		{Path: "/src/new.dat", Size: 10, ModTime: time.Now(), Metadata: map[string]string{"atime": now}},
	}
	c := chunking.NewTierAwareChunker(chunking.NewAdaptiveChunkingStrategy(&chunking.ChunkingConfig{}), sel, 0)
	chunks, err := c.GroupFilesIntoChunks(files, 1<<20)
	require.NoError(t, err)
	got := map[string]types.StorageClass{}
	for _, ch := range chunks {
		for _, f := range ch.Files {
			got[path.Base(f.Path)] = ch.PreAssignedTier
		}
	}
	assert.Equal(t, map[string]types.StorageClass{"stored.dat": types.StorageClassDeepArchive, "new.dat": types.StorageClassStandard}, got)
	dist := c.GetTierDistribution(files)
	assert.Equal(t, 1, dist[types.StorageClassDeepArchive].FileCount)
	assert.Equal(t, 1, dist[types.StorageClassStandard].FileCount)
}
