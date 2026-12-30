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
// that isn't a duration does (#1464). 0 is still taken, for the default
// (#2616); a negative is refused (TestCheckConfigFile_ANegativeBatchSizeIsRefused_3027).
func TestCheckConfigFile_BatchSizeIsAWholeNumber_3027(t *testing.T) {
	for _, v := range []string{"1.5", "100.0", `"100"`, "'7'", "true", "!!str 5", "[1]"} {
		p := writeSettingsFile(t, "magika:\n  batch_size: "+v+"\n")
		err := CheckConfigFile(p)
		if !errors.Is(err, ErrUnreadableConfig) || !strings.Contains(err.Error(), "batch_size") {
			t.Errorf("batch_size: %s: CheckConfigFile = %v, want a refusal naming batch_size", v, err)
		}
	}
	for _, v := range []string{"100", "1", "0", "!!int 50"} {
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

// TestCheckConfigFile_ANegativeBatchSizeIsRefused_3027 pins #3027, 3, as
// decided in review: a magika.batch_size below 0 stops every command, exit
// 2, as a fraction does. 0 has meant the default since #2616 (v0.55.0), so
// it is still taken; a negative was taken for the default too, though no
// doc showed one, and it reads as a mistake, not a choice.
func TestCheckConfigFile_ANegativeBatchSizeIsRefused_3027(t *testing.T) {
	for _, v := range []string{"-1", "-100", "!!int -5"} {
		p := writeSettingsFile(t, "magika:\n  batch_size: "+v+"\n")
		err := CheckConfigFile(p)
		if !errors.Is(err, ErrUnreadableConfig) ||
			!strings.Contains(err.Error(), "magika.batch_size must be 0, for the default of 100, or more") {
			t.Errorf("batch_size: %s: CheckConfigFile = %v, want a refusal naming batch_size and its range", v, err)
		}
	}
	p := writeSettingsFile(t, "magika:\n  enabled: false\n  batch_size: -1\n")
	if err := CheckConfigFile(p); !errors.Is(err, ErrUnreadableConfig) {
		t.Errorf("batch_size: -1 with magika off: CheckConfigFile = %v, want it refused all the same, as a bad timeout is", err)
	}
}
