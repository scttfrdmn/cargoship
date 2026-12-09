package pipeline

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// firstScan runs the scanner over root with sel as an upload's first run does,
// with a local resume state, and returns the records it makes for the state
// (resume.TierSettings.AccessRecords).
func firstScan(t *testing.T, root string, sel *StorageTierSelector) map[string]string {
	t.Helper()
	p := &Pipeline{config: &PipelineConfig{TierSelector: sel}, uploadState: &resume.UploadState{}}
	out := make(chan *Job, 10)
	s, err := NewScannerStage(&ScannerConfig{RootPath: root, Workers: 1,
		TierSelector: sel, TierChunkingStrategy: "tier-aware"}, out, p)
	require.NoError(t, err)
	require.NoError(t, s.Start(context.Background()))
	for range out {
	}
	require.NoError(t, s.Stop())
	require.NoError(t, s.Error())
	return p.accessRecords
}

// TestScanTiersByRecordedAccessTimes pins #1825 below the CLI: a resume's scan
// tiers a file its upload's first run recorded by the recorded access time,
// before the estimate's (PriorAccessTimes) and its own, which a read between
// the runs can have refreshed. A file it doesn't record is tiered as before.
// Without the record (as before the fix) the refreshed files are STANDARD,
// which shows the refresh took.
//
// #1835 re-review: the record applies only to the file it was made of, by its
// modification time, size and identity, so each file changed since the first
// scan in only one of the three is tiered by its own access time, STANDARD.
// A future modification time keeps the record from applying too.
func TestScanTiersByRecordedAccessTimes(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, "sub"), 0o700))
	now := time.Now()
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	at := func(rel string) string { return filepath.Join(root, filepath.FromSlash(rel)) }
	write := func(rel, body string, atime, mtime time.Time) {
		t.Helper()
		require.NoError(t, os.WriteFile(at(rel), []byte(body), 0o600))
		require.NoError(t, os.Chtimes(at(rel), atime, mtime))
	}
	stat := func(rel string) os.FileInfo {
		t.Helper()
		info, err := os.Stat(at(rel))
		require.NoError(t, err)
		return info
	}
	// The first run's view: each file accessed and modified long ago, but
	// future.dat, modified in the future.
	old := ago(400 * 24 * time.Hour)
	for _, rel := range []string{"sub/archive.bin", "edited.dat", "replaced.dat", "resized.dat", "touched.dat", "future.dat"} {
		write(rel, "cargoship-test recorded atime "+rel, old, old)
	}
	write("cold.csv", "cargoship-test recorded atime cold.csv", ago(120*24*time.Hour), ago(400*24*time.Hour))
	require.NoError(t, os.Chtimes(at("future.dat"), old, now.Add(24*time.Hour)))
	since := time.Now() // the first run starts
	recorded := firstScan(t, root, NewStorageTierSelector(true, types.StorageClassStandard))
	require.Len(t, recorded, 7)

	// Between the runs. Read since: the access time refreshed, the rest kept.
	for _, rel := range []string{"sub/archive.bin", "cold.csv", "future.dat"} {
		require.NoError(t, os.Chtimes(at(rel), now, stat(rel).ModTime()))
	}
	// Written since, and read.
	write("edited.dat", "cargoship-test recorded atime edited.dat, edited", now, now)
	// Each changed in one of the three only, and read.
	mtime := stat("replaced.dat").ModTime()
	tmp := at(".replaced.dat.tmp")
	write(".replaced.dat.tmp", "cargoship-test recorded atime REPLACED.DAT", now, mtime) // the same size and time
	require.NoError(t, os.Rename(tmp, at("replaced.dat")))
	mtime = stat("resized.dat").ModTime()
	write("resized.dat", "cargoship-test recorded atime resized.dat, resized", now, mtime)
	write("touched.dat", "cargoship-test recorded atime TOUCHED.DAT", now, ago(30*24*time.Hour))
	// New since the first run: tiered by its own access time.
	write("new.log", "cargoship-test recorded atime new.log", ago(45*24*time.Hour), old)

	byOwn := map[string]types.StorageClass{
		"archive.bin": types.StorageClassStandard, "cold.csv": types.StorageClassStandard,
		"edited.dat": types.StorageClassStandard, "replaced.dat": types.StorageClassStandard,
		"resized.dat": types.StorageClassStandard, "touched.dat": types.StorageClassStandard,
		"future.dat": types.StorageClassStandard, "new.log": types.StorageClassStandardIa,
	}
	with := func(changes map[string]types.StorageClass) map[string]types.StorageClass {
		m := map[string]types.StorageClass{}
		for k, v := range byOwn {
			m[k] = v
		}
		for k, v := range changes {
			m[k] = v
		}
		return m
	}
	for _, tc := range []struct {
		name     string
		recorded map[string]string
		since    time.Time
		prior    AccessTimes
		want     map[string]types.StorageClass
	}{
		{"recorded", recorded, since, nil, with(map[string]types.StorageClass{
			"archive.bin": types.StorageClassDeepArchive, "cold.csv": types.StorageClassGlacier})},
		{"recorded before the estimate's", recorded, since,
			AccessTimes{at("cold.csv"): now, at("new.log"): old},
			with(map[string]types.StorageClass{
				"archive.bin": types.StorageClassDeepArchive, "cold.csv": types.StorageClassGlacier,
				"new.log": types.StorageClassDeepArchive})},
		{"none recorded", nil, since, nil, byOwn},
		{"recorded, with no start to judge a write by", recorded, time.Time{}, nil, byOwn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sel := NewStorageTierSelector(true, types.StorageClassStandard)
			sel.RecordedAccessTimes = RecordedAccessesFrom(tc.recorded)
			sel.RecordedSince = tc.since
			sel.PriorAccessTimes = tc.prior
			assert.Equal(t, tc.want, scanTiers(t, root, sel))
		})
	}
}

// TestRecordedAccessTime covers the lookup the scan makes for every file: the
// record applies to the file it was made of, the same modification time,
// size and identity (#1835 re-review), not modified after the first run
// started (RecordedSince, #1835 review), and to none when that isn't known.
func TestRecordedAccessTime(t *testing.T) {
	at := time.Unix(1_700_000_000, 0)
	since := time.Unix(1_800_000_000, 0)
	mtime := since.Add(-time.Second)
	rec := RecordedAccess{AccessTime: at, ModTime: mtime, Size: 42, ID: "16777232:9"}
	sel := &StorageTierSelector{RecordedAccessTimes: map[string]RecordedAccess{"d/a.txt": rec}, RecordedSince: since}
	got, ok := sel.RecordedAccessTime("d/a.txt", mtime, 42, "16777232:9")
	assert.True(t, ok)
	assert.True(t, got.Equal(at))

	for _, tc := range []struct {
		name  string
		rel   string
		mtime time.Time
		size  int64
		id    string
	}{
		{"another modification time", "d/a.txt", mtime.Add(time.Nanosecond), 42, "16777232:9"},
		{"another size", "d/a.txt", mtime, 43, "16777232:9"},
		{"another identity", "d/a.txt", mtime, 42, "16777232:10"},
		{"a file the first run didn't scan", "d/b.txt", mtime, 42, "16777232:9"},
	} {
		_, ok := sel.RecordedAccessTime(tc.rel, tc.mtime, tc.size, tc.id)
		assert.False(t, ok, tc.name)
	}

	// A modification time after the first run started, a future one, as
	// recorded: the record doesn't apply.
	later := since.Add(time.Second)
	fut := &StorageTierSelector{RecordedAccessTimes: map[string]RecordedAccess{
		"f": {AccessTime: at, ModTime: later, Size: 1, ID: "1:2"}, "s": {AccessTime: at, ModTime: since, Size: 1, ID: "1:2"}},
		RecordedSince: since}
	_, ok = fut.RecordedAccessTime("f", later, 1, "1:2")
	assert.False(t, ok, "modified after the first run started")
	_, ok = fut.RecordedAccessTime("s", since, 1, "1:2")
	assert.True(t, ok, "modified as the first run started, not after")

	_, ok = (&StorageTierSelector{RecordedAccessTimes: sel.RecordedAccessTimes}).RecordedAccessTime("d/a.txt", mtime, 42, "16777232:9")
	assert.False(t, ok, "no first run's start to judge a write by")
	_, ok = (&StorageTierSelector{}).RecordedAccessTime("d/a.txt", mtime, 42, "16777232:9")
	assert.False(t, ok, "a selector with no record")
	var none *StorageTierSelector
	_, ok = none.RecordedAccessTime("d/a.txt", mtime, 42, "16777232:9")
	assert.False(t, ok, "no selector, no recorded access times")
}

// TestRecordedAccessEncoding pins the form a state records a file in, "ATIME
// MTIME SIZE ID", and that a record it can't decode is none.
func TestRecordedAccessEncoding(t *testing.T) {
	r := RecordedAccess{AccessTime: time.Unix(1_700_000_000, 999), ModTime: time.Unix(1_600_000_000, 123_456_789),
		Size: 4096, ID: "2049:131@1733500000.000000001"}
	s := r.String()
	assert.Equal(t, "1700000000 1600000000123456789 4096 2049:131@1733500000.000000001", s)
	got, ok := parseRecordedAccess(s)
	require.True(t, ok)
	assert.True(t, got.AccessTime.Equal(time.Unix(1_700_000_000, 0)), "the access time in seconds")
	assert.True(t, got.ModTime.Equal(r.ModTime), "the modification time to the nanosecond")
	assert.Equal(t, r.Size, got.Size)
	assert.Equal(t, r.ID, got.ID)

	spaced, ok := parseRecordedAccess("1 2 3 an id with spaces")
	require.True(t, ok)
	assert.Equal(t, "an id with spaces", spaced.ID)

	for _, bad := range []string{"", "1700000000", "1 2 3", "1 2 3 ", "x 2 3 1:2", "1 x 3 1:2", "1 2 x 1:2", "1 2 -1 1:2"} {
		_, ok := parseRecordedAccess(bad)
		assert.False(t, ok, "%q", bad)
	}
}

// TestRecordedAccessesFrom pins the conversion of a state's records to the
// selector's, leaving out one it can't decode: that file is tiered by its own
// access time.
func TestRecordedAccessesFrom(t *testing.T) {
	assert.Nil(t, RecordedAccessesFrom(nil))
	assert.Nil(t, RecordedAccessesFrom(map[string]string{}))
	assert.Nil(t, RecordedAccessesFrom(map[string]string{"a": "1700000000"}), "none decodes")
	got := RecordedAccessesFrom(map[string]string{"a": "1700000000 5 6 1:2", "d/b": "0 0 0 3:4", "bad": "1 2"})
	require.Len(t, got, 2)
	assert.Equal(t, RecordedAccess{AccessTime: time.Unix(1_700_000_000, 0), ModTime: time.Unix(0, 5), Size: 6, ID: "1:2"}, got["a"])
	assert.Equal(t, RecordedAccess{AccessTime: time.Unix(0, 0), ModTime: time.Unix(0, 0), Size: 0, ID: "3:4"}, got["d/b"])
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
// resumed run keeps none, so the first run's record stays. Each record names
// the file it was made of (#1835 re-review).
func TestRecordAccessTime(t *testing.T) {
	at := time.Unix(1_700_000_000, 0)
	st := scanStat{id: "16777232:9", size: 3, mtime: time.Unix(1_600_000_000, 123_456_789)}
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
			tc.p.recordAccessTime(tc.rel, tc.at, st)
			if tc.wants {
				assert.Equal(t, map[string]string{"a": "1700000000 1600000000123456789 3 16777232:9"}, tc.p.accessRecords)
			} else {
				assert.Empty(t, tc.p.accessRecords)
			}
		})
	}
	var none *Pipeline
	assert.NotPanics(t, func() { none.recordAccessTime("a", at, st) }, "a scanner without a pipeline")
}

// TestSaveLocalState_RecordsAccessTimes pins the record's way into the state
// file a resume loads, and out of it into the resumed config.
func TestSaveLocalState_RecordsAccessTimes(t *testing.T) {
	a := scanStat{id: "1:2", size: 10, mtime: time.Unix(1_500_000_000, 5)}
	b := scanStat{id: "1:3", size: 20, mtime: time.Unix(1_400_000_000, 0)}
	for _, tc := range []struct {
		name string
		tier *StorageTierSelector
		want map[string]string
	}{
		{"auto-tier", &StorageTierSelector{Enabled: true, HotDays: 30, ColdDays: 90, ArchiveDays: 180},
			map[string]string{"a.txt": "1700000000 1500000000000000005 10 1:2", "d/b.txt": "1600000000 1400000000000000000 20 1:3"}},
		{"no auto-tier", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &PipelineConfig{UploadID: fmt.Sprintf("u1825-%d", time.Now().UnixNano()),
				S3Bucket: "b", SourcePath: t.TempDir(), TierSelector: tc.tier}
			t.Cleanup(func() { _ = resume.DeleteState(cfg.UploadID) })
			p := &Pipeline{config: cfg, uploadState: NewUploadState(cfg), progress: &ProgressTracker{}}
			p.recordAccessTime("a.txt", time.Unix(1_700_000_000, 0), a)
			p.recordAccessTime("d/b.txt", time.Unix(1_600_000_000, 0), b)
			require.NoError(t, p.saveLocalState())

			st, err := resume.LoadState(cfg.UploadID)
			require.NoError(t, err)
			require.NotNil(t, st.Settings)
			if tc.tier == nil {
				assert.Nil(t, st.Settings.Tier, "nothing tiered, nothing recorded")
				return
			}
			require.NotNil(t, st.Settings.Tier)
			assert.Equal(t, tc.want, st.Settings.Tier.AccessRecords)

			got := &PipelineConfig{}
			ApplyUploadSettings(got, st.Settings, io.Discard)
			require.NotNil(t, got.TierSelector)
			KeepRecordedAccesses(got.TierSelector, st)
			assert.Equal(t, RecordedAccessesFrom(tc.want), got.TierSelector.RecordedAccessTimes,
				"the resumed config tiers by the record")
			assert.Len(t, got.TierSelector.RecordedAccessTimes, 2)
			assert.True(t, got.TierSelector.RecordedSince.Equal(st.StartTime), "and bounds it by the first run's start")

			// The state holds a copy, so the scan's later records don't write
			// the map a save is encoding.
			p.recordAccessTime("c.txt", time.Unix(1, 0), a)
			assert.Len(t, p.uploadState.(*resume.UploadState).Settings.Tier.AccessRecords, 2)
		})
	}
}

// TestKeepRecordedAccesses pins the one way a resume loads the records
// (#1835 review round 4): the records and their bound, the first run's start,
// together, from the state. create upload --resume loaded the records through
// ApplyUploadSettings and set no bound, so none applied, and every file read
// between the runs was tiered as just accessed.
func TestKeepRecordedAccesses(t *testing.T) {
	start := time.Unix(1_700_000_000, 0)
	records := map[string]string{"a.txt": "1600000000 1500000000000000005 10 1:2"}
	stale := func() *StorageTierSelector {
		return &StorageTierSelector{Enabled: true, RecordedSince: start.Add(time.Hour),
			RecordedAccessTimes: RecordedAccessesFrom(map[string]string{"stale.txt": "1 1 1 1:9"})}
	}
	for _, tc := range []struct {
		name      string
		state     *resume.UploadState
		want      map[string]RecordedAccess
		wantSince time.Time
	}{
		{"records", &resume.UploadState{StartTime: start,
			Settings: &resume.UploadSettings{Tier: &resume.TierSettings{AccessRecords: records}}},
			RecordedAccessesFrom(records), start},
		{"no records", &resume.UploadState{StartTime: start,
			Settings: &resume.UploadSettings{Tier: &resume.TierSettings{}}}, nil, start},
		{"no tier", &resume.UploadState{StartTime: start, Settings: &resume.UploadSettings{}}, nil, time.Time{}},
		{"no settings", &resume.UploadState{StartTime: start}, nil, time.Time{}},
		{"no state", nil, nil, time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sel := stale()
			KeepRecordedAccesses(sel, tc.state)
			assert.Equal(t, tc.want, sel.RecordedAccessTimes)
			assert.True(t, sel.RecordedSince.Equal(tc.wantSince), "%v", sel.RecordedSince)
		})
	}
	assert.NotPanics(t, func() { KeepRecordedAccesses(nil, &resume.UploadState{}) }, "no --auto-tier")

	// ApplyUploadSettings restores the thresholds, not the records: a resume
	// that called it alone tiers no file by a record.
	cfg := &PipelineConfig{}
	ApplyUploadSettings(cfg, &resume.UploadSettings{Tier: &resume.TierSettings{HotDays: 30, AccessRecords: records}}, io.Discard)
	require.NotNil(t, cfg.TierSelector)
	assert.Nil(t, cfg.TierSelector.RecordedAccessTimes)
}
