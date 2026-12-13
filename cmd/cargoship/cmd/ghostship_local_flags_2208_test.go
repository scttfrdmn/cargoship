package cmd

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGhostshipRun_FlagsOnlyAConfigReads pins #2208: --public-key and
// --config-baseline-dir are read only with --config-url, and --strict only
// with a config, so each was accepted and ignored elsewhere: `--config FILE
// --public-key X` ran the file unverified. They are usage errors now (exit
// 2), refused before the run loads AWS config. A flag set to a value that
// asks for nothing (--strict=false, --public-key "") is no request, as for
// the other flags (#1834).
func TestGhostshipRun_FlagsOnlyAConfigReads(t *testing.T) {
	cfg := writeTypoBox(t, minimalValidBox)
	src := t.TempDir()
	never := filepath.Join(t.TempDir(), "never.pem")
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"--config with --public-key", []string{"--config", cfg, "--public-key", never},
			"--public-key applies only with --config-url, whose pulled config is verified against it"},
		{"--config with --config-baseline-dir", []string{"--config", cfg, "--config-baseline-dir", t.TempDir()},
			"--config-baseline-dir applies only with --config-url"},
		{"--config with both", []string{"--config", cfg, "--public-key", never, "--config-baseline-dir", t.TempDir()},
			"--public-key applies only with --config-url"},
		{"SOURCE_DIR with --public-key", []string{src, "s3://b/p", "--writer-id", "w1", "--public-key", never},
			"--public-key applies only with --config-url"},
		{"SOURCE_DIR with --config-baseline-dir", []string{src, "s3://b/p", "--writer-id", "w1",
			"--config-baseline-dir", t.TempDir()}, "--config-baseline-dir applies only with --config-url"},
		{"SOURCE_DIR with --strict", []string{src, "s3://b/p", "--writer-id", "w1", "--strict"},
			"--strict applies only with --config or --config-url"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runGhostship(t, append([]string{"run", "--once"}, tc.args...)...)
			require.Error(t, err, out)
			assert.True(t, errors.Is(err, ErrUsage), "exit 2: %v", err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Contains(t, err.Error(), "(#2208)")
		})
	}

	// Asking for nothing isn't refused. --interval 0 without --once is a
	// usage error checked after these flags and before AWS config is loaded,
	// so each run stops there, with no request, and not for these flags.
	for _, args := range [][]string{
		{src, "s3://b/p", "--writer-id", "w1", "--strict=false"},
		{"--config", cfg, "--public-key", ""},
		{"--config", cfg, "--config-baseline-dir", ""},
		{"--config", cfg, "--strict"},
	} {
		_, err := runGhostship(t, append([]string{"run", "--interval", "0"}, args...)...)
		require.Error(t, err, "%v", args)
		assert.Contains(t, err.Error(), "--interval must be positive", "%v", args)
		assert.NotContains(t, err.Error(), "(#2208)", "%v", args)
	}
}
