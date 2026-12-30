package cost

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #3067: the alert cooldowns file and the opt-in upload history were read
// whole, with no bound, as the budget store's documents were before #3003:
// a multi-GB file there, or a configured history path that names a device,
// ran the process out of memory. Each is read to at most the bound, and one
// over it is refused, loudly, unread, and never taken for empty.

// sparseFile makes a file of size bytes at path that holds no data: over
// the bound, cheaply.
func sparseFile(t *testing.T, path string, size int64) {
	t.Helper()
	f, err := os.Create(path)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(size))
	require.NoError(t, f.Close())
}

func TestUploadHistory_AFileOverTheBoundIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "upload-history.json")
	sparseFile(t, path, maxStoreDocBytes+1)
	s := &UploadHistoryStore{enabled: true, path: path, max: 10}

	_, err := s.LoadOutcomes()
	require.Error(t, err)
	assert.ErrorContains(t, err, "read upload history "+strconv.Quote(path)+": it holds 268435457 bytes, over the "+
		"268435456 bytes (256 MiB) cargoship reads of an upload history, so it reads none of it")
	assert.ErrorContains(t, err, "To tell whether cargoship wrote it, look at how it starts and at its size")
	assert.NotErrorIs(t, err, ErrBudgetStoreCorrupt, "it is no budget store's")

	require.Error(t, s.Append(sampleOutcome("u1", time.Now())), "an append refuses it too")
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, int64(maxStoreDocBytes+1), info.Size(), "and keeps it as it was: it isn't taken for empty")
}

func TestAlertCooldowns_AFileOverTheBoundIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alert_cooldowns.json")
	sparseFile(t, path, maxStoreDocBytes+1)
	c := newAlertCooldowns()
	c.path = path

	_, err := c.read()
	require.Error(t, err)
	assert.ErrorContains(t, err, "read "+path+": it holds 268435457 bytes, over the 268435456 bytes (256 MiB) cargoship "+
		"reads of an alert cooldowns file, so it reads none of it")
	assert.ErrorContains(t, err, "To tell whether cargoship wrote it, look at how it starts and at its size")
	assert.NotErrorIs(t, err, ErrBudgetStoreCorrupt, "it is no budget store's")

	// A send warns that it can't read them, and goes by the cooldowns this
	// process holds; its delivery replaces the file with those, as the
	// error says.
	var logs bytes.Buffer
	c.logger = slog.New(slog.NewTextHandler(&logs, nil))
	k := cooldownKey{scope: "project:p", kind: AlertTypeVolumeOverQuota, channel: "webhook"}
	assert.Empty(t, c.reserve(k, time.Hour), "nothing this process holds holds it back")
	assert.Contains(t, logs.String(), "level=WARN")
	assert.Contains(t, logs.String(), "can't read the alert cooldowns")
	assert.Contains(t, logs.String(), "over the 268435456 bytes (256 MiB)")
	c.delivered(k, time.Hour)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var doc cooldownFileDoc
	require.NoError(t, json.Unmarshal(data, &doc))
	assert.Len(t, doc.Cooldowns, 1, "the delivery's, in place of it")
}
