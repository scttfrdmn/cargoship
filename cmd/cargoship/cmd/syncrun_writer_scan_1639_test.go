package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// TestLastScanNote pins #1928 review round 4's wording of a count that was
// saved but whose mark wasn't written: it said the count wasn't saved.
func TestLastScanNote(t *testing.T) {
	unmarked := fmt.Errorf("%w: %w", manifestcache.ErrLastScanNotMarked, errors.New("cargoship-test 1928: no space left"))
	assert.Equal(t, "the count of files this cycle found is saved, but not marked written, so a removal of the record "+
		"would read as one never written here: manifestcache: the last scan is saved, but not marked written: "+
		"cargoship-test 1928: no space left", lastScanNote("save the count of files this cycle found", unmarked))
	assert.Equal(t, "save the count of files this cycle found: cargoship-test 1928: read-only",
		lastScanNote("save the count of files this cycle found", errors.New("cargoship-test 1928: read-only")))
}

// scannedFiles is a scan that found n files, for checkFull.
func scannedFiles(n int) []manifest.FileInfo {
	files := make([]manifest.FileInfo, n)
	for i := range files {
		files[i] = manifest.FileInfo{Path: fmt.Sprintf("f%d.txt", i)}
	}
	return files
}

func writerScanParams(t *testing.T) syncRunParams {
	t.Helper()
	store, err := manifestcache.NewStore(t.TempDir())
	require.NoError(t, err)
	return syncRunParams{bucket: "b", prefix: "writers/w1", sourcePath: "/data", writerID: "w1", manifestCache: store}
}

// TestWriterScan_IsAnchored pins #1639's review rounds 2 and 3. The anchor is
// the count of the writer's last full version, or the most a cycle found
// since. A cycle moves the record only within the cap of the anchor, and a
// bigger drop from it keeps the record and warns, naming the counts and the
// record, on every cycle, however small its step from the cycle before.
func TestWriterScan_IsAnchored(t *testing.T) {
	p := writerScanParams(t)
	g := manifest.DeletionGuard{MaxDeleteOptIn: "max_delete_percent on this watch path in the config"}
	cycle := func(scanned int, full bool) *syncRunResult {
		t.Helper()
		res := &syncRunResult{DeltaSource: deltaSourceCache}
		res.recordScan(loadWriterScan(p), g, p.sourcePath, scanned, full, 0, time.Now())
		return res
	}
	last := func() [2]int { // the record's files and anchor
		t.Helper()
		ls, ok, err := p.manifestCache.LoadLastScan(cacheKeyFor(p))
		require.NoError(t, err)
		require.True(t, ok)
		return [2]int{ls.Files, ls.Anchor}
	}
	refusedAgainst := func(scanned int) int {
		t.Helper()
		var capErr *manifest.DeletionCapError
		err := loadWriterScan(p).checkFull(g, p.sourcePath, scannedFiles(scanned), nil)
		require.True(t, errors.As(err, &capErr), "a full version of %d files is refused: %v", scanned, err)
		return capErr.PreviousFiles
	}

	assert.Empty(t, cycle(100, true).ScanWarning, "the first count")
	assert.Equal(t, [2]int{100, 100}, last())
	assert.Empty(t, cycle(60, false).ScanWarning, "40% below the anchor is within the cap")
	assert.Equal(t, [2]int{60, 100}, last())

	res := cycle(45, false)
	assert.Equal(t, [2]int{60, 100}, last(), "within the cap of 60, but 55% below the anchor: the record stays")
	assert.Contains(t, res.ScanWarning, "the scan of /data found 45 files, 55 fewer than the 100")
	assert.Contains(t, res.ScanWarning, "55%, over the 50% cap")
	assert.Contains(t, res.ScanWarning, "raise the cap with max_delete_percent on this watch path in the config")
	record := p.manifestCache.LastScanPath(cacheKeyFor(p))
	assert.Contains(t, res.ScanWarning, removalCommand(record))
	assert.Contains(t, res.ScanWarning, hostRemoval(record))
	assert.Contains(t, cycle(45, false).ScanWarning, "55 fewer than the 100", "it warns on every cycle")
	assert.Contains(t, cycle(1, false).ScanWarning, "found 1 file, 99 fewer")
	assert.Equal(t, 100, refusedAgainst(45), "the full version is checked against the anchor")

	assert.Empty(t, cycle(120, false).ScanWarning, "a count above the anchor raises it")
	assert.Equal(t, [2]int{120, 120}, last())
	assert.Contains(t, cycle(55, false).ScanWarning, "65 fewer than the 120")
	assert.Equal(t, 120, refusedAgainst(55))

	// A full version that went ahead, say after the record was reset.
	assert.Empty(t, cycle(55, true).ScanWarning, "a full version resets the anchor")
	assert.Equal(t, [2]int{55, 55}, last())
	assert.NoError(t, loadWriterScan(p).checkFull(g, p.sourcePath, scannedFiles(30), nil))

	assert.Empty(t, cycle(0, false).ScanWarning)
	assert.Empty(t, cycle(0, true).ScanWarning)
	assert.Equal(t, [2]int{55, 55}, last(), "an empty scan never moves the record")

	g.MaxDeletePercent = 100
	assert.Empty(t, cycle(1, false).ScanWarning, "the cap is off")
	assert.Equal(t, [2]int{1, 55}, last())
}

// TestWriterScan_UnusableRecordIsNoRecord: a record that can't be used reads
// as no count, with a heartbeat warning, never as a count of 0. #3170
// review, round 4, rule C: a last scan is a cache's record, so the cycle
// replaces one that is damaged with the count it found, and notes that for
// the heartbeat (round 3 kept it, and every cycle after it read no count).
// #1923: while it
// is there, a full version is checked against the dataset, failing closed,
// and the refusal names the record's removal; so is one of a writer with no
// manifest cache, which keeps no count. One whose record was removed, the
// way past a real loss, is checked for an empty source only.
func TestWriterScan_UnusableRecordIsNoRecord(t *testing.T) {
	g := manifest.DeletionGuard{MaxDeleteOptIn: "max_delete_percent on this watch path in the config"}
	dataset := &manifest.Manifest{UploadID: "v1", SourcePath: "/data", Files: make([]manifest.FileEntry, 10)}
	for i := range dataset.Files {
		dataset.Files[i].Path = fmt.Sprintf("/data/f%d.txt", i)
	}
	t.Run("corrupt", func(t *testing.T) {
		p := writerScanParams(t)
		key := cacheKeyFor(p)
		require.NoError(t, os.MkdirAll(p.manifestCache.Dir(), 0o700))
		require.NoError(t, os.WriteFile(p.manifestCache.LastScanPath(key), []byte("{corrupt"), 0o600))
		// A record a cycle wrote, which marked its lock (#1928 review round 3).
		require.NoError(t, os.WriteFile(p.manifestCache.LastScanPath(key)+".lock", []byte("1\n"), 0o600))

		ws := loadWriterScan(p)
		assert.False(t, ws.ok)
		assert.NoError(t, ws.checkFull(g, p.sourcePath, scannedFiles(6), dataset), "6 of the dataset's 10, under the cap")
		var capErr *manifest.DeletionCapError
		err := ws.checkFull(g, p.sourcePath, scannedFiles(4), dataset)
		require.True(t, errors.As(err, &capErr), "4 of the dataset's 10, over the cap: %v", err)
		assert.Equal(t, 10, capErr.PreviousFiles, "checked against the dataset")
		record := p.manifestCache.LastScanPath(key)
		assert.Equal(t, record, capErr.UnusableRecord)
		assert.ErrorContains(t, err, "delete the record of how many files this writer's cycles found, which can't be "+
			"used, with "+removalCommand(record))
		assert.ErrorContains(t, err, "the next cycle uploads the full version and records the count it finds. Or raise "+
			"the cap with max_delete_percent on this watch path in the config")
		var empty *manifest.EmptySourceError
		assert.True(t, errors.As(ws.checkFull(g, p.sourcePath, nil, dataset), &empty))

		res := &syncRunResult{DeltaSource: deltaSourceCache}
		res.recordScan(ws, g, p.sourcePath, 3, false, 0, time.Now())
		assert.Contains(t, res.ScanWarning, "can't be used, so a full version is checked against the dataset")
		assert.Contains(t, res.ScanWarning, "corrupt")
		assert.Empty(t, res.CacheNote, "the record is replaced, not kept")
		notes := p.manifestCache.TakeReplaced(key)
		require.Len(t, notes, 1, "the replacement is noted once, for the cycle's heartbeat")
		assert.Contains(t, notes[0], "replaced the manifest cache's last scan, "+record+", which was damaged: ")
		ls, ok, err := p.manifestCache.LoadLastScan(key)
		require.NoError(t, err, "the cycle replaced it with the count it found")
		require.True(t, ok)
		assert.Equal(t, 3, ls.Files)
		assert.Equal(t, 3, ls.Anchor, "which is the anchor, as a cycle with no usable record sets it")
	})
	// #1928 review round 4 (N3): with the lock not marked, the record's
	// removal isn't a reset, so the refusal doesn't name it: with it deleted,
	// the writer reads as never recorded, and the next cycle is refused again.
	t.Run("corrupt, never marked written", func(t *testing.T) {
		p := writerScanParams(t)
		key := cacheKeyFor(p)
		require.NoError(t, os.MkdirAll(p.manifestCache.Dir(), 0o700))
		require.NoError(t, os.WriteFile(p.manifestCache.LastScanPath(key), []byte("{corrupt"), 0o600))

		ws := loadWriterScan(p)
		var capErr *manifest.DeletionCapError
		err := ws.checkFull(g, p.sourcePath, scannedFiles(4), dataset)
		require.True(t, errors.As(err, &capErr), "4 of the dataset's 10, over the cap: %v", err)
		assert.Equal(t, 10, capErr.PreviousFiles, "checked against the dataset")
		assert.Empty(t, capErr.UnusableRecord)
		assert.NotContains(t, err.Error(), "docker compose exec", "deleting it isn't a reset")
		assert.ErrorContains(t, err, "for this one cycle (100 turns it off), and put it back once the full version is "+
			"written: this writer's record of how many files its cycles found here can't be used, and no record was "+
			"marked written here, so deleting it leaves no count to check against either")
	})
	t.Run("can't be replaced", func(t *testing.T) {
		p := writerScanParams(t)
		path := p.manifestCache.LastScanPath(cacheKeyFor(p))
		require.NoError(t, os.MkdirAll(filepath.Join(path, "in-the-way"), 0o700))

		res := &syncRunResult{CacheNote: "earlier note"}
		res.recordScan(loadWriterScan(p), g, p.sourcePath, 3, false, 0, time.Now())
		assert.Contains(t, res.ScanWarning, "not a regular file")
		assert.Contains(t, res.CacheNote, "earlier note; save the count of files this cycle found")
	})
	t.Run("a record removed", func(t *testing.T) {
		p := writerScanParams(t)
		res := &syncRunResult{DeltaSource: deltaSourceCache}
		res.recordScan(loadWriterScan(p), g, p.sourcePath, 10, true, 0, time.Now())
		require.NoError(t, os.Remove(p.manifestCache.LastScanPath(cacheKeyFor(p))), "the reset a refusal names")
		ws := loadWriterScan(p)
		assert.False(t, ws.ok)
		assert.True(t, ws.reset, "the record's lock stays")
		assert.NoError(t, ws.checkFull(g, "/data", scannedFiles(1), dataset), "the way past a real loss (#1639)")
		var empty *manifest.EmptySourceError
		assert.True(t, errors.As(ws.checkFull(g, "/data", nil, dataset), &empty))
	})
	// #1928 review round 2: no record and no lock is a count never recorded
	// here, as after an upgrade, which isn't a reset.
	t.Run("never recorded", func(t *testing.T) {
		ws := loadWriterScan(writerScanParams(t))
		assert.False(t, ws.ok)
		assert.False(t, ws.reset)
		var capErr *manifest.DeletionCapError
		err := ws.checkFull(g, "/data", scannedFiles(1), dataset)
		require.True(t, errors.As(err, &capErr), "checked against the dataset: %v", err)
		assert.Equal(t, 10, capErr.PreviousFiles)
		assert.Empty(t, capErr.UnusableRecord)
		assert.NotContains(t, err.Error(), "docker compose exec", "there is no record to delete")
		assert.ErrorContains(t, err, "raise the cap with max_delete_percent on this watch path in the config for this "+
			"one cycle (100 turns it off), and put it back once the full version is written: this writer has recorded "+
			"no count of the files its cycles found here, as on the first cycle after an upgrade")
		assert.NoError(t, ws.checkFull(g, "/data", scannedFiles(6), dataset), "6 of 10, under the cap")
	})
	t.Run("no manifest cache", func(t *testing.T) {
		ws := loadWriterScan(syncRunParams{})
		var capErr *manifest.DeletionCapError
		err := ws.checkFull(g, "/data", scannedFiles(1), dataset)
		require.True(t, errors.As(err, &capErr), "no count is kept, so it is checked against the dataset: %v", err)
		assert.Equal(t, 10, capErr.PreviousFiles)
		assert.Empty(t, capErr.UnusableRecord)
		assert.NotContains(t, err.Error(), "docker compose exec", "there is no record to delete")
		assert.ErrorContains(t, err, "for this one cycle (100 turns it off), and put it back once the full version is "+
			"written: a writer with no manifest cache records no count")
		assert.NoError(t, ws.checkFull(g, "/data", scannedFiles(1), nil), "a first version")
		res := &syncRunResult{DeltaSource: deltaSourceCache}
		res.recordScan(ws, g, "/data", 1, false, 0, time.Now())
		assert.Empty(t, res.ScanWarning)
		assert.Empty(t, res.CacheNote)
	})
}
