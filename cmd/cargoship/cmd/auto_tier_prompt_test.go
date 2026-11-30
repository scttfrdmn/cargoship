package cmd

import (
	"bytes"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestAutoTierMayArchive pins when --auto-tier asks for confirmation (#1014):
// whenever it can write GLACIER or DEEP_ARCHIVE, with either --tier-strategy. It
// used to ask only for tier-aware, though youngest-file stores cold chunks in
// the archive classes too.
func TestAutoTierMayArchive(t *testing.T) {
	tests := []struct {
		name string
		sel  *pipeline.StorageTierSelector
		want bool
	}{
		{"off", nil, false},
		{"disabled", &pipeline.StorageTierSelector{}, false},
		{"on, uncapped", &pipeline.StorageTierSelector{Enabled: true}, true},
		{"capped at GLACIER", &pipeline.StorageTierSelector{Enabled: true, MaxTier: types.StorageClassGlacier}, true},
		{"capped at DEEP_ARCHIVE", &pipeline.StorageTierSelector{Enabled: true, MaxTier: types.StorageClassDeepArchive}, true},
		{"capped at STANDARD_IA", &pipeline.StorageTierSelector{Enabled: true, MaxTier: types.StorageClassStandardIa}, false},
		{"capped at STANDARD", &pipeline.StorageTierSelector{Enabled: true, MaxTier: types.StorageClassStandard}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, autoTierMayArchive(tt.sel))
		})
	}
}

// TestConfirmAutoTier pins the prompt's answers and that it names the archive
// classes and the direct-mode behaviour (#1014).
func TestConfirmAutoTier(t *testing.T) {
	sel := &pipeline.StorageTierSelector{Enabled: true, HotDays: 30, ColdDays: 90, ArchiveDays: 180}
	tests := []struct {
		answer  string
		wantErr bool
	}{
		{"y\n", false},
		{"YES\n", false},
		{"n\n", true},
		{"\n", true},
		{"", true}, // stdin closed: no answer is "no"
	}
	for _, tt := range tests {
		t.Run(strings.TrimSpace(tt.answer), func(t *testing.T) {
			var out bytes.Buffer
			err := confirmAutoTier(strings.NewReader(tt.answer), &out, sel, "youngest-file")
			if tt.wantErr {
				assert.ErrorContains(t, err, "--auto-tier cancelled")
			} else {
				assert.NoError(t, err)
			}
			for _, s := range []string{"GLACIER (not accessed for 90 days)", "DEEP_ARCHIVE (not accessed for 180 days)", "direct mode"} {
				assert.Contains(t, out.String(), s)
			}
		})
	}
}
