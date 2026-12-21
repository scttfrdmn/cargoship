package cmd

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRestoreTempNotes pins how #2660 names a stopped restore's temporary
// files a scan left out: one line each on stderr, with how to back one up,
// counted for --json, and each by name in a ghostship heartbeat.
func TestRestoreTempNotes(t *testing.T) {
	paths := []string{"/src/.cargoship-restore-0123456789abcdef01234567.tmp", "/src/sub/.cargoship-restore-89abcdef0123456789abcdef.tmp"}

	var w bytes.Buffer
	assert.Equal(t, int64(2), noteRestoreTemps(&w, paths))
	lines := strings.Split(strings.TrimSuffix(w.String(), "\n"), "\n")
	require.Len(t, lines, 2, w.String())
	for i, l := range lines {
		assert.Contains(t, l, `"`+paths[i]+`"`)
		assert.Contains(t, l, "rename it to back it up")
	}
	w.Reset()
	assert.Zero(t, noteRestoreTemps(&w, nil))
	assert.Empty(t, w.String())

	assert.Empty(t, restoreTempWarning(nil))
	one := restoreTempWarning(paths[:1])
	assert.True(t, strings.HasPrefix(one, "1 file isn't backed up"), one)
	two := restoreTempWarning(paths)
	assert.True(t, strings.HasPrefix(two, "2 files aren't backed up"), two)
	for _, p := range paths {
		assert.Equal(t, 1, strings.Count(two, `"`+p+`"`), two)
	}

	// warnSkipped, sync's, names them after the entries it skipped.
	w.Reset()
	warnSkipped(&w, &manifest.LocalTree{RestoreTemps: paths}, nil)
	assert.Equal(t, manifest.RestoreTempNote(paths[0])+manifest.RestoreTempNote(paths[1]), w.String())

	// The --json count is always there, as the others are.
	data, err := json.Marshal(skippedEntries{RestoreTemps: 2})
	require.NoError(t, err)
	assert.JSONEq(t, `{"symlinks": 0, "special": 0, "restore_temp_files": 2}`, string(data))
}
