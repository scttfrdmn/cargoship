//go:build unix

package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConfigValidate_CountsASkippedConfigWhenTheFileReadIsRefused pins #2897
// review round 1: the report's "Config File:" section and the warning for
// each file the search passed over came after the check every command makes
// of the file, whose refusal returned first. So with ./.cargoship.yaml
// skipped (others can write to it) and ./.cargoship.yml read in its place,
// holding a magika.timeout every command refuses, the report gave the ❌ and
// "Warnings: 0", and named neither file.
func TestConfigValidate_CountsASkippedConfigWhenTheFileReadIsRefused(t *testing.T) {
	isolatedHome(t)
	skipped, err := filepath.Abs(".cargoship.yaml")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(skipped, []byte("aws:\n  region: us-west-2\n"), 0o600))
	require.NoError(t, os.Chmod(skipped, 0o666))
	read, err := filepath.Abs(".cargoship.yml")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(read, []byte(floored("magika:\n  timeout: 0s\n")), 0o600))

	out, stderr, err := runConfigValidate(t, "config", "--validate")
	require.Error(t, err, "the file read is refused:\n%s\n%s", out, stderr)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.Contains(t, out, "❌ ", out)
	assert.Contains(t, out, "⚠️  Skipped: "+skipped, "the report names the file skipped:\n%s", out)
	assert.Contains(t, out, "ℹ️  Read: "+read, "and the file read:\n%s", out)
	_, summary, ok := strings.Cut(out, "Validation Summary:")
	require.True(t, ok, out)
	assert.Contains(t, summary, "Errors: 1\n", out)
	assert.Contains(t, summary, "Warnings: 1\n", "the skip is counted:\n%s", out)
}
