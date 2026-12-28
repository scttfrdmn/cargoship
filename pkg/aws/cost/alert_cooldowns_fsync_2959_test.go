package cost

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/fsync"
	"github.com/scttfrdmn/cargoship/internal/fsync/fsynctest"
)

// TestAlertCooldowns_WriteFsyncsBeforeAndAfterTheRename pins #2959 for the
// alert cooldowns file: it was renamed into place with no fsync, so a power
// loss could leave it zero-length or lose the cooldown just recorded, and the
// alert was sent again. The temp file is synced before the rename and the
// directory after it, and a failed sync fails the write.
func TestAlertCooldowns_WriteFsyncsBeforeAndAfterTheRename(t *testing.T) {
	dir := t.TempDir()
	cooldowns := func(path string, ops fsync.Ops) *alertCooldowns {
		c := newAlertCooldowns()
		c.path, c.fsync = path, ops
		now := time.Now().UTC()
		c.entries[cooldownKey{scope: "project:p", kind: AlertTypeVolumeOverQuota, channel: "webhook"}] =
			cooldownEntry{at: now, until: now.Add(time.Hour)}
		return c
	}
	path := filepath.Join(dir, "alert_cooldowns.json")
	r, ops := fsynctest.Watch(t, path)
	require.NoError(t, cooldowns(path, ops).write())
	r.Check()

	boom := errors.New("injected fsync failure")
	other := filepath.Join(dir, "other.json")
	require.ErrorIs(t, cooldowns(other, fsync.Ops{File: func(*os.File) error { return boom }}).write(), boom)
	_, err := os.Stat(other)
	assert.ErrorIs(t, err, os.ErrNotExist, "a temp file that wasn't synced isn't renamed into place")
	leftovers, err := filepath.Glob(filepath.Join(dir, "*.tmp"))
	require.NoError(t, err)
	assert.Empty(t, leftovers, "nor left behind")
	// #2960 review round 2: once the file is renamed into place, a directory
	// sync that fails doesn't fail the write; it is logged as a warning.
	var logs bytes.Buffer
	c := cooldowns(path, fsync.Ops{Dir: func(string) error { return boom }})
	c.logger = slog.New(slog.NewTextHandler(&logs, nil))
	require.NoError(t, c.write())
	assert.Contains(t, logs.String(), "level=WARN")
	assert.Contains(t, logs.String(), "couldn't be synced")
	assert.Contains(t, logs.String(), boom.Error())
}
