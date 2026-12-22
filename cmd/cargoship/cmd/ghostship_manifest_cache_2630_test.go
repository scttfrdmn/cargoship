package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGhostshipRun_WarnsOfAManifestCacheDirWithNoManifestCache pins #2630
// (F). --no-manifest-cache turns the cache off, so a --manifest-cache-dir
// given with it was accepted and never read, with nothing said: whoever
// passed it believed the agent kept its cache there. The agent says so, once,
// at startup, and runs with the cache off: the directory is neither created
// nor read. It isn't refused, as an agent whose operator added one flag beside
// the other must still start (a refusal under `restart: unless-stopped` is a
// crash loop). A --manifest-cache-dir that asks for nothing ("") gets no
// warning, and neither does either flag alone.
func TestGhostshipRun_WarnsOfAManifestCacheDirWithNoManifestCache(t *testing.T) {
	isolateDataHome(t)
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1") // the cycle fails at its first request, after startup
	src := t.TempDir()
	agent := []string{"run", src, "s3://b/nas", "--writer-id", "w1", "--ignore-budget", "--once"}
	with := func(args ...string) []string { return append(append([]string{}, agent...), args...) }

	// A directory that doesn't exist, and a file where a directory is
	// wanted, which a cache that read it would say it can't use.
	missing := filepath.Join(t.TempDir(), "cache")
	file := filepath.Join(t.TempDir(), "not-a-dir")
	require.NoError(t, os.WriteFile(file, []byte("cargoship-test 2630"), 0o600))
	for name, args := range map[string][]string{
		"--no-manifest-cache --manifest-cache-dir X":      with("--no-manifest-cache", "--manifest-cache-dir", missing),
		"--manifest-cache-dir=X --no-manifest-cache=true": with("--manifest-cache-dir="+missing, "--no-manifest-cache=true"),
		"--no-manifest-cache --manifest-cache-dir FILE":   with("--no-manifest-cache", "--manifest-cache-dir", file),
	} {
		t.Run(name, func(t *testing.T) {
			out, err := runGhostship(t, args...)
			if err != nil {
				assert.NotEqual(t, ExitUsage, ExitCode(err), "the pair isn't refused: %v", err)
				assert.NotContains(t, err.Error(), "manifest-cache")
			}
			assert.Equal(t, 1, strings.Count(out, manifestCacheDirIgnored), "the ignored flag is named once:\n%s", out)
			assert.Contains(t, out, "level=WARN", "as a warning:\n%s", out)
			assert.NotContains(t, out, "manifest cache unavailable", "the directory isn't opened:\n%s", out)
			assert.NoDirExists(t, missing, "nor created")
		})
	}
	for name, args := range map[string][]string{
		"--no-manifest-cache":                with("--no-manifest-cache"),
		"--manifest-cache-dir X":             with("--manifest-cache-dir", filepath.Join(t.TempDir(), "cache")),
		"--no-manifest-cache=false with dir": with("--no-manifest-cache=false", "--manifest-cache-dir", filepath.Join(t.TempDir(), "cache")),
		`--no-manifest-cache with dir ""`:    with("--no-manifest-cache", "--manifest-cache-dir="),
	} {
		t.Run(name, func(t *testing.T) {
			out, err := runGhostship(t, args...)
			if err != nil {
				assert.NotEqual(t, ExitUsage, ExitCode(err), "%s is refused: %v", name, err)
			}
			assert.NotContains(t, out, manifestCacheDirIgnored, "%s ignores nothing", name)
		})
	}
}
