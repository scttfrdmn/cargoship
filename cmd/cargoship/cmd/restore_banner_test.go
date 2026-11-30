package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRestoreBanner: the banner agrees with the exit code. A restore in which
// some files failed printed "Restore complete!" (#1119).
func TestRestoreBanner(t *testing.T) {
	tests := []struct {
		name  string
		stats manifest.RestoreStats
		want  string
	}{
		{"all restored", manifest.RestoreStats{Restored: 3}, "✅ Restore complete!"},
		{"all kept", manifest.RestoreStats{Skipped: 2}, "✅ Restore complete!"},
		{"some failed", manifest.RestoreStats{Restored: 2, Failed: 1}, "⚠️  Restore incomplete: 1 of 3 file(s) failed"},
		{"all failed", manifest.RestoreStats{Failed: 2}, "❌ Restore failed: no files were restored"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, restoreBanner(&tt.stats))
			assert.Equal(t, tt.stats.Failed == 0, restoreOutcomeError(&tt.stats) == nil, "banner and exit code must agree")
		})
	}
}
