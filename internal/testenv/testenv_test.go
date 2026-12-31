package testenv

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestIsolatePointsHomeAtTempDir(t *testing.T) {
	Isolate()

	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}
	if home != HomeDir() {
		t.Fatalf("UserHomeDir = %q, want the isolated %q", home, HomeDir())
	}
	if !strings.HasPrefix(filepath.Base(home), "cargoship-testhome-") {
		t.Fatalf("isolated home %q is not a testenv temp dir", home)
	}
	if got := os.Getenv("USERPROFILE"); got != home {
		t.Fatalf("USERPROFILE = %q, want %q (Windows reads it, #893)", got, home)
	}
	cfg, err := os.UserConfigDir()
	if err != nil {
		t.Fatalf("UserConfigDir: %v", err)
	}
	if !strings.HasPrefix(cfg, home) {
		t.Fatalf("UserConfigDir %q escapes the isolated home %q", cfg, home)
	}
}

func TestIsolateClearsAWSUnlessOptedIn(t *testing.T) {
	Isolate()
	if RealAWS() {
		t.Skip("real-AWS opt-in set; the credential chain is intentionally kept")
	}
	for _, name := range awsCredentialVars {
		if v, ok := os.LookupEnv(name); ok {
			t.Errorf("%s still set (%d bytes) without a real-AWS opt-in", name, len(v))
		}
	}
	for _, name := range []string{"AWS_CONFIG_FILE", "AWS_SHARED_CREDENTIALS_FILE"} {
		p := os.Getenv(name)
		if !strings.HasPrefix(p, HomeDir()) {
			t.Errorf("%s = %q, want a file under the isolated home", name, p)
			continue
		}
		fi, err := os.Stat(p)
		if err != nil || fi.Size() != 0 {
			t.Errorf("%s should be an empty file: %v", name, err)
		}
	}
}

// TestUseEmulator pins #3183: the TestMains that set these four variables
// one by one ignored each os.Setenv's error.
func TestUseEmulator(t *testing.T) {
	want := map[string]string{
		"AWS_ENDPOINT_URL":      "http://127.0.0.1:1",
		"AWS_ACCESS_KEY_ID":     "test",
		"AWS_SECRET_ACCESS_KEY": "test",
		"AWS_REGION":            "eu-west-1",
	}
	for name := range want {
		t.Setenv(name, "") // restored when the test ends
	}
	if err := UseEmulator(want["AWS_ENDPOINT_URL"], want["AWS_REGION"]); err != nil {
		t.Fatal(err)
	}
	for name, v := range want {
		if got := os.Getenv(name); got != v {
			t.Errorf("%s = %q, want %q", name, got, v)
		}
	}
}

func TestRealAWS(t *testing.T) {
	for name := range realAWSOptIns {
		t.Setenv(name, "")
	}
	if RealAWS() {
		t.Fatal("RealAWS with no opt-in set")
	}
	tests := []struct {
		name, value string
		want        bool
	}{
		{"CARGOSHIP_ENABLE_S3_INTEGRATION_TESTS", "1", true},
		{"CARGOSHIP_ENABLE_S3_INTEGRATION_TESTS", "0", false},
		{"CARGOSHIP_ENABLE_AWS_INTEGRATION_TESTS", "true", true},
		{"CARGOSHIP_ENABLE_AWS_INTEGRATION_TESTS", "1", false},
		{"CARGOSHIP_ENABLE_MULTIREGION_TESTS", "yes", true},
	}
	for _, tt := range tests {
		t.Run(tt.name+"="+tt.value, func(t *testing.T) {
			t.Setenv(tt.name, tt.value)
			if got := RealAWS(); got != tt.want {
				t.Fatalf("RealAWS() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestIsolateCoversUserCacheDir(t *testing.T) {
	Isolate()
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatalf("UserCacheDir: %v", err)
	}
	if !strings.HasPrefix(cache, HomeDir()) {
		t.Fatalf("UserCacheDir %q escapes the isolated home %q", cache, HomeDir())
	}
}

func TestSweepStaleHomes(t *testing.T) {
	tmp := t.TempDir()
	mk := func(name string, age time.Duration) string {
		p := filepath.Join(tmp, name)
		if err := os.MkdirAll(filepath.Join(p, ".cargoship"), 0o700); err != nil {
			t.Fatal(err)
		}
		when := time.Now().Add(-age)
		if err := os.Chtimes(p, when, when); err != nil {
			t.Fatal(err)
		}
		return p
	}
	stale := mk(homePrefix+"old", 7*time.Hour)
	fresh := mk(homePrefix+"new", time.Minute)
	other := mk("someone-elses-dir", 30*24*time.Hour)

	sweepStaleHomes(tmp, time.Now().Add(-staleHomeAge))

	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale home %s should be removed (err=%v)", stale, err)
	}
	for _, keep := range []string{fresh, other} {
		if _, err := os.Stat(keep); err != nil {
			t.Errorf("%s must be kept: %v", keep, err)
		}
	}
}

// TestIsolateResolvesTempDir: on Unix a test's temp directory is reached
// through no symbolic link, so a ghostship watch path made with t.TempDir()
// isn't refused as one reached through a link (#1417). Isolate runs once per
// process, so this checks it in a fresh one, started under a TMPDIR that is a
// link.
func TestIsolateResolvesTempDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix only: Windows' temp directory has no such link")
	}
	if os.Getenv("TESTENV_TMPDIR_CHILD") == "1" {
		Isolate()
		dir := t.TempDir()
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatal(err)
		}
		if resolved != dir {
			t.Errorf("t.TempDir() = %q is reached through a symbolic link (it resolves to %q)", dir, resolved)
		}
		return
	}
	target := t.TempDir()
	link := filepath.Join(t.TempDir(), "tmp-link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestIsolateResolvesTempDir$", "-test.count=1")
	cmd.Env = append(os.Environ(), "TESTENV_TMPDIR_CHILD=1", "TMPDIR="+link)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child test binary: %v\n%s", err, out)
	}
}

// TestIsolateClearsGitRepoRedirects pins #1255. Git exports GIT_DIR and its
// relatives to every process it spawns, and they beat `git -C dir` and
// cmd.Dir, so a test that runs git from the pre-commit hook operates on the
// developer's real checkout: a test identity was written to the repo's
// .git/config that way. Isolate must clear them for the whole test binary.
// Isolate runs once per process, so this checks it in a fresh one.
func TestIsolateClearsGitRepoRedirects(t *testing.T) {
	vars := []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR"}
	if os.Getenv("TESTENV_GIT_CHILD") == "1" {
		Isolate()
		for _, name := range vars {
			if v, ok := os.LookupEnv(name); ok {
				t.Errorf("%s=%s survived Isolate", name, v)
			}
		}
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestIsolateClearsGitRepoRedirects$", "-test.count=1")
	cmd.Env = append(os.Environ(), "TESTENV_GIT_CHILD=1")
	for _, name := range vars {
		cmd.Env = append(cmd.Env, name+"="+filepath.Join(t.TempDir(), "not-a-repo"))
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child test binary: %v\n%s", err, out)
	}
}

// TestIsolateClearsTheEditorVars pins #2892 review round 9: config --edit
// runs VISUAL, else EDITOR, so a test that set EDITOR alone, on a machine
// with VISUAL exported, ran the developer's own editor. Isolate clears both
// for the whole test binary; a test that needs one sets it itself. Isolate
// runs once per process, so this checks it in a fresh one.
func TestIsolateClearsTheEditorVars(t *testing.T) {
	vars := []string{"VISUAL", "EDITOR"}
	if os.Getenv("TESTENV_EDITOR_CHILD") == "1" {
		Isolate()
		for _, name := range vars {
			if v, ok := os.LookupEnv(name); ok {
				t.Errorf("%s=%s survived Isolate", name, v)
			}
		}
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestIsolateClearsTheEditorVars$", "-test.count=1")
	cmd.Env = append(os.Environ(), "TESTENV_EDITOR_CHILD=1")
	for _, name := range vars {
		cmd.Env = append(cmd.Env, name+"="+filepath.Join(t.TempDir(), "not-an-editor"))
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child test binary: %v\n%s", err, out)
	}
}
