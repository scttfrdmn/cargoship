package cmd

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRestoreOutcomeError pins the exit-code contract for restore (#336).
//
// BatchRestore is deliberately partially tolerant: it counts a per-file failure
// and continues rather than returning an error, so `err == nil` even when
// nothing was restored. Before this, the command printed "✅ Restore complete!"
// with "Files failed: 2" and exited 0 — which any script reads as success.
func TestRestoreOutcomeError(t *testing.T) {
	tests := []struct {
		name    string
		stats   manifest.RestoreStats
		wantErr bool
		wantMsg string
	}{
		{
			name:    "all restored",
			stats:   manifest.RestoreStats{Restored: 3},
			wantErr: false,
		},
		{
			name:    "nothing requested",
			stats:   manifest.RestoreStats{},
			wantErr: false,
		},
		{
			// The case that motivated the fix: a total failure must not exit 0.
			name:    "total failure",
			stats:   manifest.RestoreStats{Restored: 0, Failed: 2},
			wantErr: true,
			wantMsg: "restore failed: 0 of 2 file(s) restored",
		},
		{
			// A partial restore is still an error — the user asked for files they
			// did not get, and only they can decide whether that is acceptable.
			name:    "partial failure",
			stats:   manifest.RestoreStats{Restored: 1, Failed: 1},
			wantErr: true,
			wantMsg: "restore incomplete: 1 of 2 file(s) failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := restoreOutcomeError(&tt.stats)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("restored=%d failed=%d: got nil error, want non-nil — the exit code must reflect the failure",
						tt.stats.Restored, tt.stats.Failed)
				}
				if err.Error() != tt.wantMsg {
					t.Errorf("message mismatch:\n got %q\nwant %q", err.Error(), tt.wantMsg)
				}
				return
			}
			if err != nil {
				t.Fatalf("restored=%d failed=%d: got error %v, want nil",
					tt.stats.Restored, tt.stats.Failed, err)
			}
		})
	}
}

// TestRestoreOutcomeError_IncludesReasons pins #905: a failed restore must say
// why, not only how many, and must cap a long list.
func TestRestoreOutcomeError_IncludesReasons(t *testing.T) {
	stats := &manifest.RestoreStats{Restored: 1, Failed: 7}
	for i := 0; i < 7; i++ {
		stats.Errors = append(stats.Errors, fmt.Sprintf("reason-%d", i))
	}
	err := restoreOutcomeError(stats)
	require.Error(t, err)
	msg := err.Error()
	assert.Contains(t, msg, "restore incomplete: 7 of 8 file(s) failed")
	assert.Contains(t, msg, "reason-0")
	assert.Contains(t, msg, "reason-4")
	assert.NotContains(t, msg, "reason-5", "only the first few reasons are listed")
	assert.Contains(t, msg, "and 2 more reason(s)")

	assert.NoError(t, restoreOutcomeError(&manifest.RestoreStats{Restored: 3}))
}

// TestDownloadOutcomeError pins #2047: download's error said "restore
// failed: 0 of 1 file(s) restored". It says "download" now, with the same
// exit-code contract and the same reasons.
func TestDownloadOutcomeError(t *testing.T) {
	for _, tt := range []struct {
		stats manifest.RestoreStats
		want  string
	}{
		{manifest.RestoreStats{Restored: 3}, ""},
		{manifest.RestoreStats{}, ""},
		{manifest.RestoreStats{Failed: 2}, "download failed: 0 of 2 file(s) downloaded"},
		{manifest.RestoreStats{Restored: 1, Failed: 1}, "download incomplete: 1 of 2 file(s) failed"},
		{manifest.RestoreStats{Failed: 1, Errors: []string{"reason-0"}}, "download failed: 0 of 1 file(s) downloaded:\n  reason-0"},
	} {
		err := downloadOutcomeError(&tt.stats)
		if tt.want == "" {
			assert.NoError(t, err, "%+v", tt.stats)
			continue
		}
		if assert.Error(t, err, "%+v: the exit code must reflect the failure", tt.stats) {
			assert.Equal(t, tt.want, err.Error())
		}
	}
}
