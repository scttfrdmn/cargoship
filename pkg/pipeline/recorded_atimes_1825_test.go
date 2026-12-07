package pipeline

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestScanTiersByRecordedAccessTimes pins #1825 below the CLI: a resume's scan
// tiers a file its upload's first run recorded by the recorded access time,
// before the estimate's (PriorAccessTimes) and its own, which a read between
// the runs can have refreshed. A file it doesn't record is tiered as before.
// Without the record (as before the fix) the refreshed files are STANDARD,
// which shows the refresh took.
func TestScanTiersByRecordedAccessTimes(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, "sub"), 0o700))
	now := time.Now()
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	write := func(rel string, atime, mtime time.Time) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.WriteFile(p, []byte("cargoship-test recorded atime "+rel), 0o600))
		require.NoError(t, os.Chtimes(p, atime, mtime))
	}
	// The first run started an hour ago.
	since := ago(time.Hour)
	// Refreshed since the first run, which tiered them by these.
	write("sub/archive.bin", now, ago(400*24*time.Hour))
	write("cold.csv", now, ago(400*24*time.Hour))
	// New since the first run: tiered by its own access time.
	write("new.log", ago(45*24*time.Hour), ago(400*24*time.Hour))
	// #1835 review: written since the first run started, a real access, so
	// tiered by its own access time whatever the first run recorded.
	write("edited.dat", now, now)
	recorded := map[string]int64{
		"sub/archive.bin": ago(400 * 24 * time.Hour).Unix(),
		"cold.csv":        ago(120 * 24 * time.Hour).Unix(),
		"edited.dat":      ago(400 * 24 * time.Hour).Unix(),
	}

	for _, tc := range []struct {
		name     string
		recorded map[string]int64
		since    time.Time
		prior    AccessTimes
		want     map[string]types.StorageClass
	}{
		{"recorded", recorded, since, nil, map[string]types.StorageClass{
			"archive.bin": types.StorageClassDeepArchive, "cold.csv": types.StorageClassGlacier,
			"new.log": types.StorageClassStandardIa, "edited.dat": types.StorageClassStandard}},
		{"recorded before the estimate's", recorded, since,
			AccessTimes{filepath.Join(root, "cold.csv"): now, filepath.Join(root, "new.log"): ago(400 * 24 * time.Hour)},
			map[string]types.StorageClass{
				"archive.bin": types.StorageClassDeepArchive, "cold.csv": types.StorageClassGlacier,
				"new.log": types.StorageClassDeepArchive, "edited.dat": types.StorageClassStandard}},
		{"none recorded", nil, since, nil, map[string]types.StorageClass{
			"archive.bin": types.StorageClassStandard, "cold.csv": types.StorageClassStandard,
			"new.log": types.StorageClassStandardIa, "edited.dat": types.StorageClassStandard}},
		{"recorded, with no start to judge a write by", recorded, time.Time{}, nil, map[string]types.StorageClass{
			"archive.bin": types.StorageClassStandard, "cold.csv": types.StorageClassStandard,
			"new.log": types.StorageClassStandardIa, "edited.dat": types.StorageClassStandard}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sel := NewStorageTierSelector(true, types.StorageClassStandard)
			sel.RecordedAccessTimes = RecordedAccessTimesFrom(tc.recorded)
			sel.RecordedSince = tc.since
			sel.PriorAccessTimes = tc.prior
			assert.Equal(t, tc.want, scanTiers(t, root, sel))
		})
	}
}

// TestRecordedAccessTime covers the lookup the scan makes for every file.
// #1835 review: the record applies to a file not modified after the first run
// started (RecordedSince), and to none when that isn't known.
func TestRecordedAccessTime(t *testing.T) {
	at := time.Unix(1_700_000_000, 0)
	since := time.Unix(1_800_000_000, 0)
	before, after := since.Add(-time.Second), since.Add(time.Second)
	sel := &StorageTierSelector{RecordedAccessTimes: AccessTimes{"d/a.txt": at}, RecordedSince: since}
	got, ok := sel.RecordedAccessTime("d/a.txt", before)
	assert.True(t, ok)
	assert.True(t, got.Equal(at))
	_, ok = sel.RecordedAccessTime("d/a.txt", since)
	assert.True(t, ok, "modified as the first run started, not after")
	_, ok = sel.RecordedAccessTime("d/a.txt", after)
	assert.False(t, ok, "a file written since the first run started")
	_, ok = sel.RecordedAccessTime("d/b.txt", before)
	assert.False(t, ok, "a file the first run didn't scan")
	_, ok = (&StorageTierSelector{RecordedAccessTimes: AccessTimes{"d/a.txt": at}}).RecordedAccessTime("d/a.txt", before)
	assert.False(t, ok, "no first run's start to judge a write by")
	_, ok = (&StorageTierSelector{}).RecordedAccessTime("d/a.txt", before)
	assert.False(t, ok, "a selector with no record")
	var none *StorageTierSelector
	_, ok = none.RecordedAccessTime("d/a.txt", before)
	assert.False(t, ok, "no selector, no recorded access times")
}

// TestRecordedAccessTimesFrom pins the conversion of a state's record, Unix
// seconds, to the selector's times.
func TestRecordedAccessTimesFrom(t *testing.T) {
	assert.Nil(t, RecordedAccessTimesFrom(nil))
	assert.Nil(t, RecordedAccessTimesFrom(map[string]int64{}))
	got := RecordedAccessTimesFrom(map[string]int64{"a": 1_700_000_000, "d/b": 0})
	require.Len(t, got, 2)
	assert.True(t, got["a"].Equal(time.Unix(1_700_000_000, 0)))
	assert.True(t, got["d/b"].Equal(time.Unix(0, 0)))
}

// TestScanRelPath pins the key the scan records a file's access time under:
// its slash-separated path below the source, and none for the source itself or
// a path outside it.
func TestScanRelPath(t *testing.T) {
	root := filepath.Join(string(filepath.Separator)+"src", "tree")
	for _, tc := range []struct {
		path, want string
	}{
		{filepath.Join(root, "a.txt"), "a.txt"},
		{filepath.Join(root, "d", "e", "f.txt"), "d/e/f.txt"},
		{root, ""},
		{filepath.Dir(root), ""},
		{filepath.Join(filepath.Dir(root), "other", "a.txt"), ""},
		{filepath.Join(root, "..dotted"), "..dotted"},
	} {
		assert.Equal(t, tc.want, scanRelPath(root, tc.path), tc.path)
	}
}

// TestRecordAccessTime pins which runs record the access times their scan
// tiered by: only an --auto-tier run that keeps a local resume state. A
// resumed run keeps none, so the first run's record stays.
func TestRecordAccessTime(t *testing.T) {
	at := time.Unix(1_700_000_000, 0)
	tier := &StorageTierSelector{Enabled: true}
	for _, tc := range []struct {
		name  string
		p     *Pipeline
		rel   string
		at    time.Time
		wants bool
	}{
		{"a tier-aware run with a state", &Pipeline{config: &PipelineConfig{TierSelector: tier}, uploadState: &resume.UploadState{}}, "a", at, true},
		{"no state", &Pipeline{config: &PipelineConfig{TierSelector: tier}}, "a", at, false},
		{"no tier selector", &Pipeline{config: &PipelineConfig{}, uploadState: &resume.UploadState{}}, "a", at, false},
		{"tiering disabled", &Pipeline{config: &PipelineConfig{TierSelector: &StorageTierSelector{}}, uploadState: &resume.UploadState{}}, "a", at, false},
		{"no path", &Pipeline{config: &PipelineConfig{TierSelector: tier}, uploadState: &resume.UploadState{}}, "", at, false},
		{"no access time", &Pipeline{config: &PipelineConfig{TierSelector: tier}, uploadState: &resume.UploadState{}}, "a", time.Time{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.p.recordAccessTime(tc.rel, tc.at)
			if tc.wants {
				assert.Equal(t, map[string]int64{"a": at.Unix()}, tc.p.accessTimes)
			} else {
				assert.Empty(t, tc.p.accessTimes)
			}
		})
	}
	var none *Pipeline
	assert.NotPanics(t, func() { none.recordAccessTime("a", at) }, "a scanner without a pipeline")
}

// TestSaveLocalState_RecordsAccessTimes pins the record's way into the state
// file a resume loads, and out of it into the resumed config.
func TestSaveLocalState_RecordsAccessTimes(t *testing.T) {
	for _, tc := range []struct {
		name string
		tier *StorageTierSelector
		want map[string]int64
	}{
		{"auto-tier", &StorageTierSelector{Enabled: true, HotDays: 30, ColdDays: 90, ArchiveDays: 180},
			map[string]int64{"a.txt": 1_700_000_000, "d/b.txt": 1_600_000_000}},
		{"no auto-tier", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &PipelineConfig{UploadID: fmt.Sprintf("u1825-%d", time.Now().UnixNano()),
				S3Bucket: "b", SourcePath: t.TempDir(), TierSelector: tc.tier}
			t.Cleanup(func() { _ = resume.DeleteState(cfg.UploadID) })
			p := &Pipeline{config: cfg, uploadState: NewUploadState(cfg), progress: &ProgressTracker{}}
			p.recordAccessTime("a.txt", time.Unix(1_700_000_000, 0))
			p.recordAccessTime("d/b.txt", time.Unix(1_600_000_000, 0))
			require.NoError(t, p.saveLocalState())

			st, err := resume.LoadState(cfg.UploadID)
			require.NoError(t, err)
			require.NotNil(t, st.Settings)
			if tc.tier == nil {
				assert.Nil(t, st.Settings.Tier, "nothing tiered, nothing recorded")
				return
			}
			require.NotNil(t, st.Settings.Tier)
			assert.Equal(t, tc.want, st.Settings.Tier.AccessTimes)

			got := &PipelineConfig{}
			ApplyUploadSettings(got, st.Settings)
			require.NotNil(t, got.TierSelector)
			assert.Equal(t, RecordedAccessTimesFrom(tc.want), got.TierSelector.RecordedAccessTimes,
				"the resumed config tiers by the record")

			// The state holds a copy, so the scan's later records don't write
			// the map a save is encoding.
			p.recordAccessTime("c.txt", time.Unix(1, 0))
			assert.Len(t, p.uploadState.(*resume.UploadState).Settings.Tier.AccessTimes, 2)
		})
	}
}
