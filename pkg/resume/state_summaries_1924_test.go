package resume

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// TestListStateSummaries pins what a ghostship agent lists of the states
// each cycle (#1924 review round 2): each state's summary, with the cycle
// and writer from its settings, newest first. A state that doesn't parse
// and one whose upload id isn't its name are skipped, and returned for the
// agent's log (#1906); a temp file is passed over.
func TestListStateSummaries(t *testing.T) {
	tag := fmt.Sprintf("%x", time.Now().UnixNano())
	start := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	older := &UploadState{UploadID: "summary-old-" + tag, StartTime: start, SourceDir: "/data", Bucket: "b",
		Prefix: "base/writers/w1", Settings: &UploadSettings{Cycle: CycleGhostship, WriterID: "w1",
			TrackDeletes: new(true)}}
	newer := &UploadState{UploadID: "summary-new-" + tag, StartTime: start.Add(time.Hour), SourceDir: "/other",
		Bucket: "b2", Prefix: "p", Completed: true, Settings: &UploadSettings{}}
	for _, s := range []*UploadState{older, newer} {
		require.NoError(t, SaveState(s))
		id := s.UploadID
		t.Cleanup(func() { _ = RemoveStateAsAsked(id, io.Discard) })
	}
	dir, err := GetStateDir()
	require.NoError(t, err)
	other, err := json.Marshal(&UploadState{Floor: floor.Mark, UploadID: "summary-elsewhere-" + tag, StartTime: start,
		Settings: &UploadSettings{}})
	require.NoError(t, err)
	for name, data := range map[string][]byte{
		"summary-broken-" + tag + StateFileExtension:  []byte("{cargoship-test 1924"),
		"summary-renamed-" + tag + StateFileExtension: other,
		"summary-temp-" + tag + StateTempExtension:    other,
	} {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, data, 0o600))
		t.Cleanup(func() { _ = os.Remove(path) })
	}

	all, skipped, err := ListStateSummaries()
	require.NoError(t, err)
	var mySkipped []string
	for _, s := range skipped {
		if strings.HasSuffix(s.UploadID, tag) {
			mySkipped = append(mySkipped, s.String())
		}
	}
	require.Len(t, mySkipped, 2, "skipped: %q", mySkipped)
	assert.Contains(t, mySkipped[0], "the local resume state of upload summary-broken-"+tag+" can't be read, so it is skipped: "+
		"failed to parse state file")
	assert.Contains(t, mySkipped[1], "upload summary-renamed-"+tag+" can't be read, so it is skipped: upload ID mismatch")
	var mine []StateSummary
	for _, s := range all {
		if strings.HasSuffix(s.UploadID, tag) {
			require.WithinDuration(t, time.Now(), s.LastSave, time.Minute, "%s's last save", s.UploadID)
			s.LastSave = time.Time{}
			mine = append(mine, s)
		}
	}
	assert.Equal(t, []StateSummary{
		{UploadID: newer.UploadID, StartTime: newer.StartTime, SourceDir: "/other", Bucket: "b2", Prefix: "p", Completed: true},
		{UploadID: older.UploadID, StartTime: older.StartTime, SourceDir: "/data", Bucket: "b", Prefix: "base/writers/w1",
			Cycle: CycleGhostship, WriterID: "w1"},
	}, mine)
}

// TestListStateSummaries_DecodesOnlyTheSummary pins #1924 review round 2's
// F5: the agent parsed every state each cycle, for each watch path, a
// state's whole file list included, which may hold millions of names. Its
// summaries allocate about the file's bytes, which it reads, and not the
// file list built from them.
func TestListStateSummaries_DecodesOnlyTheSummary(t *testing.T) {
	big := &UploadState{UploadID: fmt.Sprintf("summary-big-%x", time.Now().UnixNano()), StartTime: time.Now(),
		SourceDir: "/elsewhere", Bucket: "b", Prefix: "p", FileHashes: map[string]string{}, Settings: &UploadSettings{}}
	for i := range 200000 {
		big.FileHashes[fmt.Sprintf("/elsewhere/dir/file-%07d.dat", i)] = fmt.Sprintf("%064x", i)
	}
	require.NoError(t, SaveState(big))
	t.Cleanup(func() { _ = RemoveStateAsAsked(big.UploadID, io.Discard) })
	dir, err := GetStateDir()
	require.NoError(t, err)
	fi, err := os.Stat(filepath.Join(dir, big.UploadID+StateFileExtension))
	require.NoError(t, err)

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	all, _, err := ListStateSummaries()
	runtime.ReadMemStats(&after)
	require.NoError(t, err)
	found := false
	for _, s := range all {
		found = found || s.UploadID == big.UploadID
	}
	require.True(t, found, "the big state is listed")
	assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(fi.Size())*3/2,
		"bytes allocated, for a state file of %d bytes", fi.Size())
}
