package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestLoadConfig_TransferAccelerationRefused pins #1493: s3.use_transfer_acceleration
// was accepted and never read. true is refused at load, naming the key; false
// (as in examples/cost-config.yaml) still loads.
func TestLoadConfig_TransferAccelerationRefused(t *testing.T) {
	for _, tc := range []struct {
		name, doc string
		refused   bool
	}{
		{"true", "s3:\n  bucket: b\n  use_transfer_acceleration: true\n", true},
		{"false", "s3:\n  bucket: b\n  use_transfer_acceleration: false\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "c.yaml")
			require.NoError(t, os.WriteFile(path, []byte(tc.doc), 0o600))
			_, err := loadConfig(path)
			if !tc.refused {
				require.NoError(t, err)
				return
			}
			if err == nil || !strings.Contains(err.Error(), "use_transfer_acceleration") || !strings.Contains(err.Error(), "not supported") {
				t.Fatalf("loadConfig = %v, want an error saying use_transfer_acceleration is not supported", err)
			}
		})
	}
}
