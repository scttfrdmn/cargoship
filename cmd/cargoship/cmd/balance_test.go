package cmd

import (
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRefuseRelocatedRebalance pins #1023 and #1209: balance --execute runs only
// where the manifest records the upload, in both bucket and prefix.
func TestRefuseRelocatedRebalance(t *testing.T) {
	tests := []struct {
		name           string
		recBucket      string
		recPrefix      string
		bucket, prefix string
		wantErr        bool
	}{
		{"same location", "b", "data", "b", "data", false},
		{"slashes differ only", "b", "data/", "b", "data", false},
		{"no recorded bucket", "", "data", "b", "data", false},
		{"bucket root", "b", "", "b", "", false},
		{"copied to another prefix", "b", "staging", "b", "final", true},
		{"copied to another bucket", "b", "data", "b-copy", "data", true},
		{"copied to another bucket and prefix", "b", "data", "b-copy", "other", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &manifest.Manifest{UploadID: "u1", Bucket: tt.recBucket, Prefix: tt.recPrefix}
			err := refuseRelocatedRebalance(m, tt.bucket, tt.prefix)
			if (err != nil) != tt.wantErr {
				t.Fatalf("refuseRelocatedRebalance = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), "copied or moved") {
				t.Errorf("error %q does not say the upload was copied or moved", err)
			}
			if err != nil && !strings.Contains(err.Error(), "refusing to rebalance u1") {
				t.Errorf("error %q does not say %q", err, "refusing to rebalance u1")
			}
		})
	}
}
