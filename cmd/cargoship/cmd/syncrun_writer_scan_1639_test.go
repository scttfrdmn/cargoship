package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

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
		err := loadWriterScan(p).checkFull(g, p.sourcePath, scanned)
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
	assert.Contains(t, res.ScanWarning, "`docker compose exec ghostship rm '"+record+"'`")
	assert.Contains(t, res.ScanWarning, "`rm '"+record+"'` on a host")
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
	assert.NoError(t, loadWriterScan(p).checkFull(g, p.sourcePath, 30))

	assert.Empty(t, cycle(0, false).ScanWarning)
	assert.Empty(t, cycle(0, true).ScanWarning)
	assert.Equal(t, [2]int{55, 55}, last(), "an empty scan never moves the record")

	g.MaxDeletePercent = 100
	assert.Empty(t, cycle(1, false).ScanWarning, "the cap is off")
	assert.Equal(t, [2]int{1, 55}, last())
}

// TestWriterScan_UnusableRecordIsNoRecord: a record that can't be used reads
// as no record, with a heartbeat warning, never as a count of 0, and a cycle
// replaces it. One that can't be replaced is a cache note.
func TestWriterScan_UnusableRecordIsNoRecord(t *testing.T) {
	g := manifest.DeletionGuard{}
	t.Run("corrupt", func(t *testing.T) {
		p := writerScanParams(t)
		key := cacheKeyFor(p)
		require.NoError(t, os.MkdirAll(p.manifestCache.Dir(), 0o700))
		require.NoError(t, os.WriteFile(p.manifestCache.LastScanPath(key), []byte("{corrupt"), 0o600))

		ws := loadWriterScan(p)
		assert.False(t, ws.ok)
		assert.NoError(t, ws.checkFull(g, p.sourcePath, 3), "no record checks a full version only for an empty source")
		var empty *manifest.EmptySourceError
		assert.True(t, errors.As(ws.checkFull(g, p.sourcePath, 0), &empty))

		res := &syncRunResult{DeltaSource: deltaSourceCache}
		res.recordScan(ws, g, p.sourcePath, 3, false, 0, time.Now())
		assert.Contains(t, res.ScanWarning, "can't be used")
		assert.Contains(t, res.ScanWarning, "corrupt")
		assert.Empty(t, res.CacheNote)
		ls, ok, err := p.manifestCache.LoadLastScan(key)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, 3, ls.Files, "the cycle replaced it")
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
	t.Run("no manifest cache", func(t *testing.T) {
		ws := loadWriterScan(syncRunParams{})
		assert.NoError(t, ws.checkFull(g, "/data", 1))
		res := &syncRunResult{DeltaSource: deltaSourceCache}
		res.recordScan(ws, g, "/data", 1, false, 0, time.Now())
		assert.Empty(t, res.ScanWarning)
		assert.Empty(t, res.CacheNote)
	})
}
