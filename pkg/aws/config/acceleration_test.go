package config

import (
	"strings"
	"testing"
)

// TestS3Config_TransferAccelerationRefused pins #1493:
// S3Config.UseTransferAcceleration was accepted and never read, so a config
// that asked for S3 Transfer Acceleration got none, and no word about it.
// CargoShip doesn't support it (it bills extra per GB and needs the bucket set
// up), so both validators refuse it, naming the key; false is still fine.
func TestS3Config_TransferAccelerationRefused(t *testing.T) {
	base := S3Config{
		Bucket: "my-bucket", StorageClass: StorageClassStandard, Concurrency: 4,
		MultipartThreshold: 100 << 20, MultipartChunkSize: 10 << 20,
	}
	for _, tc := range []struct {
		name     string
		validate func(*S3Config) error
	}{
		{"Validate", (*S3Config).Validate},
		{"ValidateStrict", (*S3Config).ValidateStrict},
		{"ValidateWithDefaults", (*S3Config).ValidateWithDefaults},
	} {
		t.Run(tc.name, func(t *testing.T) {
			off := base
			if err := tc.validate(&off); err != nil {
				t.Fatalf("use_transfer_acceleration: false must validate: %v", err)
			}
			on := base
			on.UseTransferAcceleration = true
			err := tc.validate(&on)
			if err == nil {
				t.Fatal("use_transfer_acceleration: true was accepted; CargoShip doesn't use it")
			}
			if !strings.Contains(err.Error(), "use_transfer_acceleration") || !strings.Contains(err.Error(), "not supported") {
				t.Errorf("error %q must name the key and say it isn't supported", err)
			}
		})
	}
}
