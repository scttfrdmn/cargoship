package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/config"
)

// TestMagikaConfig_ReadsBooleansAsTheOtherKeys pins #2889: the magika
// booleans were decoded by viper's loose conversion, not decodeBool, so the
// upload commands read a quoted "true" and a 1 as true, and every command
// refused yes, on and off, exit 2, which every other boolean key takes. Each
// is read now as security.require_encryption is: a plain spelling as its
// value, and a quoted one, or a number, refused by the check every command
// makes first.
func TestMagikaConfig_ReadsBooleansAsTheOtherKeys(t *testing.T) {
	for _, tc := range []struct {
		name, yaml string
		refused    bool
		want       config.MagikaConfig // the booleans read, when not refused
	}{
		{"yes", "magika:\n  enabled: yes\n", false, config.MagikaConfig{Enabled: true, EnableCache: true}},
		{"On, off", "magika:\n  enabled: On\n  enable_cache: off\n", false, config.MagikaConfig{Enabled: true}},
		{"y, n, Yes", "magika:\n  enabled: y\n  use_mime_type: Yes\n  enable_cache: n\n", false,
			config.MagikaConfig{Enabled: true, UseMimeType: true}},
		{"true, NO", "magika:\n  enabled: true\n  include_scores: NO\n", false, config.MagikaConfig{Enabled: true, EnableCache: true}},
		{"quoted true", "magika:\n  enabled: \"true\"\n", true, config.MagikaConfig{}},
		{"single-quoted yes", "magika:\n  enabled: 'yes'\n", true, config.MagikaConfig{}},
		{"one", "magika:\n  enabled: 1\n", true, config.MagikaConfig{}},
		{"zero", "magika:\n  enable_cache: 0\n", true, config.MagikaConfig{}},
		{"!!str on", "magika:\n  use_mime_type: !!str on\n", true, config.MagikaConfig{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("XDG_CONFIG_HOME", "")
			t.Chdir(t.TempDir())
			p := filepath.Join(home, ".cargoship.yaml")
			require.NoError(t, os.WriteFile(p, []byte(floored(tc.yaml)), 0o600))
			viper.Reset()
			t.Cleanup(viper.Reset)

			err := config.CheckConfigFile("")
			if tc.refused {
				require.ErrorIs(t, err, config.ErrUnreadableConfig, "every command runs with %q", tc.yaml)
				assert.Contains(t, err.Error(), "must be true or false")
				return
			}
			require.NoError(t, err, "every command refuses %q", tc.yaml)
			captureStderr(t, initConfig)
			m := magikaConfigFromViper()
			require.NotNil(t, m, "the upload commands read no magika section from %q", tc.yaml)
			got := config.MagikaConfig{Enabled: m.Enabled, EnableCache: m.EnableCache, UseMimeType: m.UseMimeType,
				IncludeScores: m.IncludeScores}
			assert.Equal(t, tc.want, got)
		})
	}
}
