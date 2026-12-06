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

// TestWriterScan_MovesOnlyWithinTheCap pins #1639's review: a cycle moves
// the writer's count only when its scan is within the cap of it, and a bigger
// drop keeps the count and warns, naming the counts and the record.
func TestWriterScan_MovesOnlyWithinTheCap(t *testing.T) {
	p := writerScanParams(t)
	g := manifest.DeletionGuard{MaxDeleteOptIn: "max_delete_percent on this watch path in the config"}
	cycle := func(scanned int) *syncRunResult {
		t.Helper()
		res := &syncRunResult{}
		res.recordScan(loadWriterScan(p), g, p.sourcePath, scanned, time.Now())
		return res
	}
	last := func() int {
		t.Helper()
		ls, ok, err := p.manifestCache.LoadLastScan(cacheKeyFor(p))
		require.NoError(t, err)
		require.True(t, ok)
		return ls.Files
	}

	assert.Empty(t, cycle(100).ScanWarning, "the first count")
	assert.Equal(t, 100, last())
	assert.Empty(t, cycle(60).ScanWarning, "40% fewer is within the cap")
	assert.Equal(t, 60, last())

	res := cycle(20)
	assert.Equal(t, 60, last(), "two thirds fewer keeps the count")
	assert.Contains(t, res.ScanWarning, "the scan of /data found 20 files, 40 fewer than the 60")
	assert.Contains(t, res.ScanWarning, "66%, over the 50% cap")
	assert.Contains(t, res.ScanWarning, "raise the cap with max_delete_percent on this watch path in the config")
	assert.Contains(t, res.ScanWarning, p.manifestCache.LastScanPath(cacheKeyFor(p)))
	assert.Contains(t, cycle(1).ScanWarning, "found 1 file, 59 fewer")
	err := loadWriterScan(p).checkFull(g, p.sourcePath, 20)
	var capErr *manifest.DeletionCapError
	require.True(t, errors.As(err, &capErr), "the full version is checked against 60: %v", err)
	assert.Equal(t, 40, capErr.Deleted)

	assert.Empty(t, cycle(80).ScanWarning, "the files are back")
	assert.Equal(t, 80, last())
	assert.NoError(t, loadWriterScan(p).checkFull(g, p.sourcePath, 80))

	g.MaxDeletePercent = 100
	assert.Empty(t, cycle(1).ScanWarning, "the cap is off")
	assert.Equal(t, 1, last())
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

		res := &syncRunResult{}
		res.recordScan(ws, g, p.sourcePath, 3, time.Now())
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
		res.recordScan(loadWriterScan(p), g, p.sourcePath, 3, time.Now())
		assert.Contains(t, res.ScanWarning, "not a regular file")
		assert.Contains(t, res.CacheNote, "earlier note; save the count of files this cycle found")
	})
	t.Run("no manifest cache", func(t *testing.T) {
		ws := loadWriterScan(syncRunParams{})
		assert.NoError(t, ws.checkFull(g, "/data", 1))
		res := &syncRunResult{}
		res.recordScan(ws, g, "/data", 1, time.Now())
		assert.Empty(t, res.ScanWarning)
		assert.Empty(t, res.CacheNote)
	})
}
