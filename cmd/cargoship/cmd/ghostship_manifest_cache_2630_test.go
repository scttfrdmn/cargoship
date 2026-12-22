package cmd

import (
	"strings"
	"testing"
)

// TestGhostshipRun_RefusesAManifestCacheDirWithNoManifestCache pins #2630
// (F). --no-manifest-cache turns the cache off, so a --manifest-cache-dir
// given with it was accepted and never read: whoever passed it believed the
// agent kept its cache there. The pair is refused, exit 2, as other flags
// that would be ignored are (#1632, #2208, #2316). A --manifest-cache-dir
// that asks for nothing ("") is still accepted, and so is either flag alone.
func TestGhostshipRun_RefusesAManifestCacheDirWithNoManifestCache(t *testing.T) {
	isolateDataHome(t)
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1") // a command that got past the check fails at its first request
	src := t.TempDir()
	dir := t.TempDir()
	agent := []string{"run", src, "s3://b/nas", "--writer-id", "w1", "--ignore-budget", "--once"}
	refused := map[string][]string{
		"--no-manifest-cache --manifest-cache-dir X": append(append([]string{}, agent...),
			"--no-manifest-cache", "--manifest-cache-dir", dir),
		"--manifest-cache-dir=X --no-manifest-cache=true": append(append([]string{}, agent...),
			"--manifest-cache-dir="+dir, "--no-manifest-cache=true"),
	}
	for name, args := range refused {
		t.Run(name, func(t *testing.T) {
			out, err := runGhostship(t, args...)
			if err == nil {
				t.Fatalf("%s was accepted:\n%s", name, out)
			}
			if code := ExitCode(err); code != ExitUsage {
				t.Errorf("exit code %d, want %d (usage): %v", code, ExitUsage, err)
			}
			if !strings.Contains(err.Error(), "--manifest-cache-dir applies only without --no-manifest-cache") ||
				!strings.Contains(err.Error(), "#2630") {
				t.Errorf("the error doesn't say --manifest-cache-dir is for runs with the cache: %v", err)
			}
		})
	}
	accepted := map[string][]string{
		"--no-manifest-cache":                append(append([]string{}, agent...), "--no-manifest-cache"),
		"--manifest-cache-dir X":             append(append([]string{}, agent...), "--manifest-cache-dir", dir),
		"--no-manifest-cache=false with dir": append(append([]string{}, agent...), "--no-manifest-cache=false", "--manifest-cache-dir", dir),
		`--no-manifest-cache with dir ""`:    append(append([]string{}, agent...), "--no-manifest-cache", "--manifest-cache-dir="),
	}
	for name, args := range accepted {
		t.Run(name, func(t *testing.T) {
			if _, err := runGhostship(t, args...); err != nil && strings.Contains(err.Error(), "--no-manifest-cache") {
				t.Errorf("%s was refused: %v", name, err)
			}
		})
	}
}
