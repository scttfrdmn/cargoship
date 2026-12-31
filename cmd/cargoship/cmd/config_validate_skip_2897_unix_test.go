//go:build unix

package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runConfigValidate runs the root command with args and returns what it
// wrote to stdout and, apart, to stderr, where initConfig says of the files
// the search skipped.
func runConfigValidate(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	viper.Reset()
	t.Cleanup(viper.Reset)
	var buf bytes.Buffer
	stderr = captureStderr(t, func() {
		stdout = captureStdout(t, func() {
			root := NewRootCmd(&buf)
			root.SetArgs(args)
			root.SetOut(&buf)
			root.SetErr(&buf)
			err = root.Execute()
		})
	})
	return stdout + buf.String(), stderr, err
}

// TestConfigValidate_CountsAWorkingDirConfigItSkipped pins #2897: config
// --validate in a directory whose ./.cargoship.yaml others can write to
// skipped the file (#2709), said so on stderr alone, then reported
// "Warnings: 0" and "Configuration is valid!", exit 0. The skip is a counted
// warning in the report now, naming the file and why, and the report doesn't
// say the configuration is valid: none of the file's settings apply, and
// nothing checked them. The commands run without the file, so it is a
// warning, exit 0, not a refusal.
func TestConfigValidate_CountsAWorkingDirConfigItSkipped(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mode  os.FileMode
		other string // a file the search reads in its place, "" for none
	}{
		{"others can write to it", 0o666, ""},
		{"others can write to it, a .yml read in its place", 0o666, ".cargoship.yml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolatedHome(t)
			p, err := filepath.Abs(".cargoship.yaml")
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(p, []byte(floored("aws:\n  region: us-west-2\n")), 0o600))
			require.NoError(t, os.Chmod(p, tc.mode))
			if tc.other != "" {
				require.NoError(t, os.WriteFile(tc.other, []byte(floored("aws:\n  region: eu-west-2\n")), 0o600))
			}

			out, stderr, err := runConfigValidate(t, "config", "--validate")
			require.NoError(t, err, "a skip is a warning: the commands run without the file\n%s\n%s", out, stderr)
			assert.Contains(t, stderr, "Warning: skipping "+p+": ", "initConfig still warns")

			_, summary, ok := strings.Cut(out, "Validation Summary:")
			require.True(t, ok, out)
			assert.Contains(t, summary, "Warnings: 1\n", "the skip is counted:\n%s", out)
			assert.Contains(t, summary, "skipping "+p+": ", "the report names the file:\n%s", out)
			assert.Contains(t, summary, "(mode 0666)", "and says why:\n%s", out)
			assert.NotContains(t, out, "Configuration is valid", "nothing checked the file the search skipped")
			assert.Contains(t, out, p+" was skipped", "the closing line names it:\n%s", out)
			assert.Equal(t, 1, strings.Count(out, "⚠️  Skipped: "+p), "the report's check line names it:\n%s", out)
			if tc.other != "" {
				assert.Contains(t, out, "✅ Region: eu-west-2", "the file read in its place is checked:\n%s", out)
			} else {
				assert.NotContains(t, out, "us-west-2", "the skipped file's settings aren't shown as checked:\n%s", out)
			}

			// Made yours alone, it is read, and valid.
			require.NoError(t, os.Chmod(p, 0o600))
			out, stderr, err = runConfigValidate(t, "config", "--validate")
			require.NoError(t, err, "%s\n%s", out, stderr)
			assert.Contains(t, out, "Warnings: 0\n", out)
			assert.Contains(t, out, "✅ Configuration is valid!", out)
			assert.Contains(t, out, "✅ Region: us-west-2", out)
		})
	}
}

// TestConfigValidate_CountsAConfigOfAnotherFormat pins #2897's class: a
// ~/.cargoship.toml, which the search ignores and warns of on stderr, was
// "Warnings: 0" in config --validate's report too.
func TestConfigValidate_CountsAConfigOfAnotherFormat(t *testing.T) {
	home := isolatedHome(t)
	toml := filepath.Join(home, ".cargoship.toml")
	require.NoError(t, os.WriteFile(toml, []byte("[aws]\nregion = \"us-west-2\"\n"), 0o600))

	out, stderr, err := runConfigValidate(t, "config", "--validate")
	require.NoError(t, err, "%s\n%s", out, stderr)
	_, summary, ok := strings.Cut(out, "Validation Summary:")
	require.True(t, ok, out)
	assert.Contains(t, summary, "Warnings: 1\n", out)
	assert.Contains(t, summary, "ignoring "+toml+": CargoShip reads YAML config only", out)
}
