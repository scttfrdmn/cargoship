package staging

import (
	"os"
	"path/filepath"
	"testing"
)

// TestCompressionHistory_EnvironmentVariableIsRemoved pins #1256:
// CARGOSHIP_COMPRESSION_HISTORY is gone. It switched on a compression-ratio
// history file for the staging transporter's predictor, which no command has
// built since --transporter staging became an alias of basic (v0.45.0). The
// history is in memory only, so setting the variable writes nothing.
func TestCompressionHistory_EnvironmentVariableIsRemoved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.json")
	t.Setenv("CARGOSHIP_COMPRESSION_HISTORY", path)

	h := NewCompressionHistory()
	h.AddResult("text/plain", 1024, 0.4)

	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("CARGOSHIP_COMPRESSION_HISTORY still writes %s (stat err=%v)", path, err)
	}
	if got := h.GetAverageRatio("text/plain", 1024); got != 0.4 {
		t.Errorf("in-memory history average = %v, want 0.4", got)
	}
}
