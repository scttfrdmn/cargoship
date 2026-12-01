//go:build integration

package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// smallTree is a source that qualifies for automatic direct mode (#1243).
func smallTree(t *testing.T) string {
	t.Helper()
	return writeSourceTree(t, map[string]string{
		"a.txt":     "cargoship-test direct mode a\n",
		"sub/b.txt": "cargoship-test direct mode b\n",
		"run.sh":    "#!/bin/sh\n",
	})
}

// uploadMode uploads src under prefix with args and reports whether the one
// upload there went direct (no chunks) or packed (chunks).
func (e *uploadEmulator) uploadMode(t *testing.T, src, prefix string, args ...string) (direct bool) {
	t.Helper()
	_, err := e.upload(t, src, prefix, args...)
	require.NoError(t, err)
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	require.Len(t, ms[0].Files, 3)
	return ms[0].TotalChunks == 0
}

// TestUpload_DirectUploadFlagModes pins #1243. --direct-upload=false only meant
// "not forced": upload hard-coded automatic direct mode on, and NewPipeline
// forced it on again, so a small tree still went direct. Threshold 0 was
// replaced by the 500 MB default. The flag is now tri-state, and threshold 0
// means no automatic direct upload.
func TestUpload_DirectUploadFlagModes(t *testing.T) {
	e := newUploadEmulator(t)
	src := smallTree(t)
	tests := []struct {
		name       string
		args       []string
		wantDirect bool
	}{
		{"unset is automatic", nil, true},
		{"--direct-upload forces direct", []string{"--direct-upload"}, true},
		{"--direct-upload=true forces direct", []string{"--direct-upload=true"}, true},
		{"--direct-upload=false packs into chunks", []string{"--direct-upload=false"}, false},
		{"--direct-upload-threshold-mb 0 turns automatic direct mode off", []string{"--direct-upload-threshold-mb", "0"}, false},
		{"--direct-upload overrides threshold 0", []string{"--direct-upload", "--direct-upload-threshold-mb", "0"}, true},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prefix := "mode-" + string(rune('a'+i))
			assert.Equal(t, tt.wantDirect, e.uploadMode(t, src, prefix, tt.args...))
		})
	}
}

// TestUpload_DirectUploadFlagConflicts: contradictory or meaningless values
// are usage errors (exit 2), not a silent choice.
func TestUpload_DirectUploadFlagConflicts(t *testing.T) {
	e := newUploadEmulator(t)
	src := smallTree(t)
	for _, args := range [][]string{
		{"--direct-upload=false", "--force-direct-upload"},
		{"--direct-upload-threshold-mb", "-1"},
	} {
		_, err := e.upload(t, src, "conflict", args...)
		require.Error(t, err, "%v", args)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v: %v", args, err)
	}
	assert.Empty(t, e.keys(t, "conflict"))
}
