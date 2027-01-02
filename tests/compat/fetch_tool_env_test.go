//go:build compat

package compat

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestDownloadGivesGhTheFetchToolEnv pins #3235's exemption for gh: download
// runs gh with the proxy variables the test binary was started with, not the
// network block's dead ones. Under the block, gh release download on a cold
// cache met the dead proxy, every released binary was skipped, and the lane
// passed. A stand-in gh records its environment and fails, so nothing is
// fetched.
func TestDownloadGivesGhTheFetchToolEnv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in gh is a shell script")
	}
	bin := t.TempDir()
	envFile := filepath.Join(t.TempDir(), "gh-env")
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\nenv > \"$CARGOSHIP_FAKE_GH_ENV\"\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CARGOSHIP_FAKE_GH_ENV", envFile)
	t.Setenv("CARGOSHIP_COMPAT_CACHE", t.TempDir())

	if err := download("v0.0.0", "cargoship_0.0.0_linux_amd64.tar.gz", t.TempDir()); err == nil {
		t.Fatal("download succeeded with a gh that fails")
	}
	data, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatalf("the stand-in gh didn't run: %v", err)
	}
	// The block's values, not its variables' names, which only
	// internal/testenv may spell.
	for _, line := range strings.Split(string(data), "\n") {
		if _, v, _ := strings.Cut(line, "="); v == "http://127.0.0.1:9" || v == "localhost,127.0.0.1,::1" {
			t.Errorf("gh ran with the network block's %q; want the proxy variables the test binary was started with", line)
		}
	}
}
