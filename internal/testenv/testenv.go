// Package testenv isolates a test binary from the developer's real home
// directory and AWS configuration (#1048) and, unless the run opts into real
// AWS, from every host outside loopback (#3235).
//
// Before this existed, `go test ./...` wrote ~/.cargoship.yaml,
// ~/.cargoship-context and ~/.cargoship/state on the developer's machine, and an
// emulator-less test could pick up the real AWS profile. Every test package
// whose code can reach a home-directory path calls Isolate from an init
// function in a _test.go file; scripts/ci/check-test-home-isolation.sh enforces
// that.
//
// Isolate runs in init rather than TestMain so it works under every build-tag
// combination (several packages have integration-only TestMains) and before any
// test or TestMain body runs.
package testenv

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// homePrefix names every isolated home under os.TempDir().
const homePrefix = "cargoship-testhome-"

// staleHomeAge is how old an isolated home must be before a later test binary
// deletes it. Isolate runs from init, so no hook runs after the tests to remove
// the binary's own home; instead each run sweeps homes left by earlier runs.
// Six hours is far beyond the longest test timeout (30m), so a home still in
// use by a concurrently running binary is never removed.
const staleHomeAge = 6 * time.Hour

// realAWSOptIns are the environment switches that opt a test run into real AWS.
// When any is set, the AWS credential chain is left alone (only its file paths
// are pinned to the developer's real ~/.aws so a profile keeps working under the
// isolated HOME).
var realAWSOptIns = map[string]string{
	"CARGOSHIP_ENABLE_S3_INTEGRATION_TESTS":  "1",
	"CARGOSHIP_ENABLE_AWS_INTEGRATION_TESTS": "true",
	"CARGOSHIP_ENABLE_MULTIREGION_TESTS":     "",
}

// awsCredentialVars are cleared when no real-AWS opt-in is set, so a test that
// forgets to point at the emulator cannot fall through to real credentials.
var awsCredentialVars = []string{
	"AWS_PROFILE",
	"AWS_DEFAULT_PROFILE",
	"AWS_ACCESS_KEY_ID",
	"AWS_SECRET_ACCESS_KEY",
	"AWS_SESSION_TOKEN",
	"AWS_WEB_IDENTITY_TOKEN_FILE",
	"AWS_ROLE_ARN",
}

// gitRepoVars make git ignore `git -C dir` and cmd.Dir and operate on another
// repository. Git exports them to every process it spawns, so `go test` run
// from the pre-commit hook inherits the developer's checkout in them, and a
// test's git call writes there: a test identity reached the real .git/config
// that way (#1255). Isolate clears them for the whole test binary; a test that
// needs one sets it itself.
var gitRepoVars = []string{
	"GIT_DIR",
	"GIT_WORK_TREE",
	"GIT_INDEX_FILE",
	"GIT_COMMON_DIR",
	"GIT_OBJECT_DIRECTORY",
	"GIT_ALTERNATE_OBJECT_DIRECTORIES",
	"GIT_PREFIX",
}

// editorVars name the editor a command runs, config --edit's among them:
// VISUAL, else EDITOR. A test that set EDITOR alone, on a machine with VISUAL
// exported, ran the developer's own editor (#2892 review round 9). Isolate
// clears both for the whole test binary; a test that needs one sets it
// itself.
var editorVars = []string{"VISUAL", "EDITOR"}

var (
	once    sync.Once
	homeDir string
	initErr error
)

// Isolate points HOME, USERPROFILE, the XDG base directories and (for Windows)
// APPDATA/LOCALAPPDATA at a fresh
// temporary directory and, unless the run opted into real AWS, points the AWS
// shared config and credentials files at empty files and clears AWS credential
// variables.
//
// Without a real-AWS opt-in it also blocks the network (#3235): it sets
// HTTPS_PROXY and HTTP_PROXY to http://127.0.0.1:9, a dead loopback port, and
// NO_PROXY to localhost,127.0.0.1,::1, replacing any value they had. On Unix
// it sets https_proxy, http_proxy and no_proxy to the same, as Python,
// botocore and curl read those first; on Windows, whose variable names are
// case-insensitive, they are the same variables. Every HTTP(S) request the
// test binary, or a process it starts, sends to a host outside loopback is
// then refused at once, whatever endpoint a test sets, clears or forgets; the
// emulator and httptest servers, on loopback, are unaffected. There is no
// exemption: nothing records the values it replaced, and no child of a test
// gets them back (#3249 round 3). The go command a test runs gets the block
// too (RunGo, with GOPROXY=off, so it fetches nothing), and what needs the
// network, a cold module cache or a released binary, is fetched before the
// tests, outside the test binary. It leaves AWS_ENDPOINT_URL alone. With an
// opt-in, it sets none of them. Isolate runs from init, before any
// transport reads the proxy variables, which net/http reads once per
// process.
//
// The block holds for code that takes its proxy from those variables, and
// for children whose environment test code builds the ways
// TestChildEnvsComeFromTheEnvironment, a source guard, allows. The guard is
// a second line against accidental forms, not a proof: it doesn't follow a
// helper's parameters, nested selectors, index expressions or pointers, or
// writes through a shared backing array (append(env[:0], …),
// sort.Sort(sort.StringSlice(env))), or go or gh named by a constant from
// another file (const goBin = "go"). The guarantee is the OS's:
// scripts/ci/without-network.sh runs a command where no packet leaves the
// machine but to loopback, in a network namespace on Linux and under
// sandbox-exec on macOS. CI's Linux unit and integration lanes and the
// macOS smoke lane run in it, and so does the pre-commit hook's go test
// (which, on a Linux box that can make no namespace, warns and runs with
// the block alone). Run go test locally the same way:
//
//	bash scripts/ci/without-network.sh go test -short ./...
//
// It also clears the variables that point git at another
// repository (gitRepoVars), so a test's git call can't reach the developer's
// checkout, and those that name an editor (editorVars), so no test runs the
// developer's own. Go's build and module caches are pinned to their real locations
// first, so tests that invoke the go tool don't rebuild or re-download. On
// Unix, TMPDIR is pointed at the temp directory with its symbolic links
// resolved (resolveTempDir).
//
// It is idempotent and panics on failure: a test binary that can't isolate
// itself must not run against the real home directory.
func Isolate() {
	once.Do(func() { homeDir, initErr = isolate() })
	if initErr != nil {
		panic(fmt.Sprintf("testenv: isolate test environment: %v", initErr))
	}
}

// HomeDir returns the isolated home directory (empty before Isolate).
func HomeDir() string { return homeDir }

// UseEmulator points the AWS SDK of every test the binary runs at the S3
// emulator at url, with test credentials and region, as a TestMain does
// before m.Run (#3183). Its error names the variable it couldn't set.
func UseEmulator(url, region string) error {
	for _, kv := range [][2]string{
		{"AWS_ENDPOINT_URL", url},
		{"AWS_ACCESS_KEY_ID", "test"},
		{"AWS_SECRET_ACCESS_KEY", "test"},
		{"AWS_REGION", region},
	} {
		if err := os.Setenv(kv[0], kv[1]); err != nil {
			return fmt.Errorf("set %s: %w", kv[0], err)
		}
	}
	return nil
}

// RealAWS reports whether the run opted into real AWS.
func RealAWS() bool {
	for name, want := range realAWSOptIns {
		v, ok := os.LookupEnv(name)
		if !ok || v == "" {
			continue
		}
		if want == "" || v == want {
			return true
		}
	}
	return false
}

func isolate() (string, error) {
	realHome, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve real home: %w", err)
	}
	realCache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("resolve real cache dir: %w", err)
	}
	pinIfUnset("GOCACHE", filepath.Join(realCache, "go-build"))
	pinIfUnset("GOPATH", filepath.Join(realHome, "go"))
	pinIfUnset("GOMODCACHE", filepath.Join(os.Getenv("GOPATH"), "pkg", "mod"))

	resolveTempDir()
	sweepStaleHomes(os.TempDir(), time.Now().Add(-staleHomeAge))
	dir, err := os.MkdirTemp("", homePrefix)
	if err != nil {
		return "", fmt.Errorf("create isolated home: %w", err)
	}
	set := map[string]string{
		"HOME":            dir,
		"USERPROFILE":     dir,
		"XDG_CONFIG_HOME": filepath.Join(dir, ".config"),
		"XDG_CACHE_HOME":  filepath.Join(dir, ".cache"),
		"XDG_DATA_HOME":   filepath.Join(dir, ".local", "share"),
		"XDG_STATE_HOME":  filepath.Join(dir, ".local", "state"),
		// Windows resolves os.UserConfigDir/UserCacheDir from these, not HOME.
		"APPDATA":      filepath.Join(dir, "AppData", "Roaming"),
		"LOCALAPPDATA": filepath.Join(dir, "AppData", "Local"),
	}
	if RealAWS() {
		// Keep the developer's profile resolvable under the new HOME.
		pinIfUnset("AWS_CONFIG_FILE", filepath.Join(realHome, ".aws", "config"))
		pinIfUnset("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(realHome, ".aws", "credentials"))
	} else {
		awsDir := filepath.Join(dir, ".aws")
		if err := os.MkdirAll(awsDir, 0o700); err != nil {
			return "", fmt.Errorf("create isolated aws dir: %w", err)
		}
		for _, name := range []string{"config", "credentials"} {
			if err := os.WriteFile(filepath.Join(awsDir, name), nil, 0o600); err != nil {
				return "", fmt.Errorf("create empty aws %s: %w", name, err)
			}
		}
		set["AWS_CONFIG_FILE"] = filepath.Join(awsDir, "config")
		set["AWS_SHARED_CREDENTIALS_FILE"] = filepath.Join(awsDir, "credentials")
		set["AWS_EC2_METADATA_DISABLED"] = "true"
		blockNetwork(set)
		for _, name := range awsCredentialVars {
			if err := os.Unsetenv(name); err != nil {
				return "", fmt.Errorf("unset %s: %w", name, err)
			}
		}
	}
	for k, v := range set {
		if err := os.Setenv(k, v); err != nil {
			return "", fmt.Errorf("set %s: %w", k, err)
		}
	}
	for _, name := range append(slices.Clone(gitRepoVars), editorVars...) {
		if err := os.Unsetenv(name); err != nil {
			return "", fmt.Errorf("unset %s: %w", name, err)
		}
	}
	return dir, nil
}

// resolveTempDir points TMPDIR at os.TempDir() with every symbolic link in its
// path resolved, so t.TempDir() returns a path reached through no link. A
// ghostship watch path reached through a link, in any directory above it, is
// refused without follow_root_symlink (#1417), and the usual TMPDIR on macOS
// (/var/folders/..., where /var is a link) or one on a linked scratch disk is
// such a path. A test that needs a link makes one. Unix only: Windows has no
// such link in its temp directory, and EvalSymlinks there also rewrites short
// (8.3) names.
func resolveTempDir() {
	if runtime.GOOS == "windows" {
		return
	}
	resolved, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil || resolved == filepath.Clean(os.TempDir()) {
		return
	}
	_ = os.Setenv("TMPDIR", resolved)
}

func pinIfUnset(name, value string) {
	if os.Getenv(name) == "" {
		_ = os.Setenv(name, value)
	}
}

// sweepStaleHomes removes isolated homes under tmp last modified before cutoff.
// Best effort: a home that can't be read or removed is left alone.
func sweepStaleHomes(tmp string, cutoff time.Time) {
	entries, err := os.ReadDir(tmp)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), homePrefix) {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		_ = os.RemoveAll(filepath.Join(tmp, e.Name()))
	}
}
