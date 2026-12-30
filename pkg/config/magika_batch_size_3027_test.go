package config

import (
	"errors"
	"strings"
	"testing"
)

// TestCheckConfigFile_BatchSizeIsAWholeNumber_3027 pins #3027, 3: the
// upload commands read magika.batch_size by viper's loose decode, so 1.5
// was taken as 1, a quoted "100" as 100, and true as 1, with no word. A
// value that isn't a whole number stops every command now, as a timeout
// that isn't a duration does (#1464). Below 1 is still taken, for the
// default (#2616).
func TestCheckConfigFile_BatchSizeIsAWholeNumber_3027(t *testing.T) {
	for _, v := range []string{"1.5", "100.0", `"100"`, "'7'", "true", "!!str 5", "[1]"} {
		p := writeSettingsFile(t, "magika:\n  batch_size: "+v+"\n")
		err := CheckConfigFile(p)
		if !errors.Is(err, ErrUnreadableConfig) || !strings.Contains(err.Error(), "batch_size") {
			t.Errorf("batch_size: %s: CheckConfigFile = %v, want a refusal naming batch_size", v, err)
		}
	}
	for _, v := range []string{"100", "1", "0", "-1", "!!int 50"} {
		p := writeSettingsFile(t, "magika:\n  batch_size: "+v+"\n")
		if err := CheckConfigFile(p); err != nil {
			t.Errorf("batch_size: %s: CheckConfigFile = %v, want nil", v, err)
		}
	}
}

// TestMagikaConfig_EffectiveBatchSize_3027: below 1, the default, which the
// detector uses (pkg/detection) and config --show shows.
func TestMagikaConfig_EffectiveBatchSize_3027(t *testing.T) {
	def := DefaultConfig().Magika.BatchSize
	for set, want := range map[int]int{0: def, -5: def, 1: 1, 250: 250} {
		if got := (MagikaConfig{BatchSize: set}).EffectiveBatchSize(); got != want {
			t.Errorf("EffectiveBatchSize of %d = %d, want %d", set, got, want)
		}
	}
}
