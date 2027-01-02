package testenv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// The network block (#3235). Without a real-AWS opt-in, Isolate sends every
// HTTP(S) request to a host outside loopback to deadProxy, a loopback port
// nothing listens on, so it is refused before it leaves the machine, with
// no DNS lookup or TLS handshake, whatever endpoint a test sets, clears or
// forgets. net/http's default transport, the AWS SDK's and cargoship's own
// (BuildTransport in pkg/aws/config) take the proxy from these variables,
// upper case first; Python, botocore and curl take it lower case first. None
// proxies a loopback address, so the emulator and every httptest server are
// reached as before.
const (
	deadProxy       = "http://127.0.0.1:9"
	loopbackNoProxy = "localhost,127.0.0.1,::1"
)

// networkVars are the proxy variables the block sets: both spellings, or on
// Windows, whose variable names are case-insensitive, the upper-case ones,
// which are the lower-case ones too.
func networkVars() []string {
	if runtime.GOOS == "windows" {
		return []string{"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY"}
	}
	return []string{"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "https_proxy", "http_proxy", "no_proxy"}
}

// blockedValue is what the block sets the proxy variable name to.
func blockedValue(name string) string {
	if strings.EqualFold(name, "NO_PROXY") {
		return loopbackNoProxy
	}
	return deadProxy
}

// isNetworkVar reports whether name is one of the block's variables, in any
// spelling.
func isNetworkVar(name string) bool {
	return slices.ContainsFunc(networkVars(), func(v string) bool { return strings.EqualFold(v, name) })
}

// networkBlocked reports whether Isolate blocked the network: false before
// Isolate, and under a real-AWS opt-in. Isolate writes it once, inside its
// sync.Once, before any test reads it. Nothing records the values the block
// replaced: no child of a test gets them back (#3249 round 3).
var networkBlocked bool

// blockNetwork adds the block's variables, at their blocked values, to set,
// the environment isolate sets without a real-AWS opt-in.
func blockNetwork(set map[string]string) {
	networkBlocked = true
	for _, name := range networkVars() {
		set[name] = blockedValue(name)
	}
}

// Environ returns the environment for a process a test starts: os.Environ()
// without each variable drop reports (nil drops none), then add. It never
// drops the network block's variables, and while the block is on it ends
// with each of them at the block's value, whatever the test's process has
// since set, cleared or added, so no entry lifts the block (#3235). A test
// that leaves a variable out of a child's environment (GIT_DIR, say) uses it
// rather than a filter of its own; TestChildEnvsComeFromTheEnvironment fails
// on a filter of its own.
func Environ(drop func(name string) bool, add ...string) []string {
	env := os.Environ()
	if drop != nil {
		env = slices.DeleteFunc(env, func(kv string) bool {
			name, _, _ := strings.Cut(kv, "=")
			return !isNetworkVar(name) && drop(name)
		})
	}
	env = append(env, add...)
	if networkBlocked {
		for _, name := range networkVars() {
			env = append(env, name+"="+blockedValue(name))
		}
	}
	return env
}

// ErrColdModuleCache is RunGo's error when the go command needs a module
// the module cache lacks. RunGo runs go with GOPROXY=off, so it fetches
// nothing: the cache is filled before the tests, outside the test binary.
var ErrColdModuleCache = errors.New("the module cache is cold: run `go mod download` (and `go build ./...` with this lane's tags) before the tests")

// coldCacheMark is what go writes when it needs a module the cache lacks
// and GOPROXY=off keeps it from fetching one: to standard error as it fails,
// or, for go list -e, in a package's Error, exiting 0.
const coldCacheMark = "module lookup disabled by GOPROXY=off"

// RunGo runs the go command with args in dir, as a test that builds a
// binary or lists packages does, and returns what it writes to standard
// output. The go command has no exemption from the network block (#3235):
// its environment is Environ's, with add, then GOPROXY=off and
// GOFLAGS=-mod=readonly over any inherited, so it fetches nothing and
// changes no go.mod. A module the cache lacks fails it with
// ErrColdModuleCache, whose message says what to run first; any other
// failure is an error that holds what go wrote to standard error. Test code
// runs go through it alone (TestChildEnvsComeFromTheEnvironment fails on
// another way).
func RunGo(ctx context.Context, dir string, add []string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = dir
	cmd.Env = Environ(nil, slices.Concat(add, []string{"GOPROXY=off", "GOFLAGS=-mod=readonly"})...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	for _, b := range [][]byte{stderr.Bytes(), out} {
		if i := bytes.Index(b, []byte(coldCacheMark)); i >= 0 {
			line := b[bytes.LastIndexByte(b[:i], '\n')+1:]
			if j := bytes.IndexByte(line, '\n'); j >= 0 {
				line = line[:j]
			}
			return out, fmt.Errorf("%w (#3235); go %s in %s: %s", ErrColdModuleCache, strings.Join(args, " "), dir, strings.TrimSpace(string(line)))
		}
	}
	if err != nil {
		return out, fmt.Errorf("go %s in %s: %w\n%s", strings.Join(args, " "), dir, err, stderr.Bytes())
	}
	return out, nil
}

// SealedEnv returns the whole environment for a program a test can't trust
// with its own, such as a released cargoship binary that tests/e2e's fixture
// generator runs (#2007). It is built from nothing, so no variable of the
// machine running the test reaches the program: PATH=/usr/bin:/bin, so it
// finds no magika and no aws CLI; a home, XDG directories and TMPDIR under
// dir; AWS config and credentials files that are empty; the dummy
// credentials test/test, region us-east-1 and no profile; endpoint as its
// only AWS endpoint; and every spelling of the proxy variables at trapURL, a
// proxy of the test's own that records and refuses a request bound off
// loopback, with NO_PROXY and no_proxy at loopback alone. trapURL must be
// http://<loopback IP>:<port>, not a name, so the environment can move
// Isolate's network block to another loopback port but never lift it
// (#3235); any other is an error. It is the one environment built from
// nothing that test code may give a child. Called again with the same
// arguments, it returns the same environment.
func SealedEnv(dir, endpoint, trapURL string) ([]string, error) {
	trap, err := proxyTrapEnv(trapURL)
	if err != nil {
		return nil, err
	}
	home := filepath.Join(dir, "home")
	tmp := filepath.Join(dir, "tmp")
	empty := filepath.Join(dir, "empty")
	for _, d := range []string{home, tmp} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("sealed environment: %w", err)
		}
	}
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		return nil, fmt.Errorf("sealed environment: %w", err)
	}
	return append([]string{
		"PATH=/usr/bin:/bin",
		"HOME=" + home,
		"USERPROFILE=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
		"XDG_DATA_HOME=" + filepath.Join(home, ".local", "share"),
		"XDG_STATE_HOME=" + filepath.Join(home, ".local", "state"),
		"TMPDIR=" + tmp,
		"AWS_CONFIG_FILE=" + empty,
		"AWS_SHARED_CREDENTIALS_FILE=" + empty,
		"AWS_ACCESS_KEY_ID=test",
		"AWS_SECRET_ACCESS_KEY=test",
		"AWS_REGION=us-east-1",
		"AWS_EC2_METADATA_DISABLED=true",
		"AWS_ENDPOINT_URL=" + endpoint,
	}, trap...), nil
}

// proxyTrapEnv returns the entries that send every request bound off
// loopback to trapURL: HTTPS_PROXY, HTTP_PROXY and their lower-case
// spellings at it, and NO_PROXY and no_proxy at loopback alone. trapURL must
// be an http URL with a port at a loopback IP address.
func proxyTrapEnv(trapURL string) ([]string, error) {
	u, err := url.Parse(trapURL)
	if err != nil {
		return nil, fmt.Errorf("proxy trap URL %q: %w", trapURL, err)
	}
	addr, err := netip.ParseAddr(u.Hostname())
	if u.Scheme != "http" || u.Port() == "" || err != nil || !addr.IsLoopback() {
		return nil, fmt.Errorf("proxy trap URL %q is not http://<loopback IP>:<port>", trapURL)
	}
	return []string{
		"HTTPS_PROXY=" + trapURL,
		"HTTP_PROXY=" + trapURL,
		"https_proxy=" + trapURL,
		"http_proxy=" + trapURL,
		"NO_PROXY=" + loopbackNoProxy,
		"no_proxy=" + loopbackNoProxy,
	}, nil
}
