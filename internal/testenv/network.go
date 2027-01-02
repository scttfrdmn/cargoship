package testenv

import (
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

// envValue is a variable's value, or that it was unset.
type envValue struct {
	value string
	set   bool
}

// networkOriginals holds each of the block's variables as the test binary was
// started with it, before Isolate blocked it. It is nil while the block is
// off: before Isolate, and under a real-AWS opt-in. Isolate writes it once,
// inside its sync.Once, before any test reads it.
var networkOriginals map[string]envValue

// blockNetwork records the block's variables as they are and adds their
// blocked values to set, the environment isolate sets without a real-AWS
// opt-in.
func blockNetwork(set map[string]string) {
	networkOriginals = map[string]envValue{}
	for _, name := range networkVars() {
		v, ok := os.LookupEnv(name)
		networkOriginals[name] = envValue{v, ok}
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
	if networkOriginals != nil {
		for _, name := range networkVars() {
			env = append(env, name+"="+blockedValue(name))
		}
	}
	return env
}

// fetchCommands are what UseFetchToolEnv serves: each tool's subcommands
// that fetch what a cold cache lacks and run no code of the test's. go run,
// go test and go generate run code of the test's, with the exemption's
// proxies; go build, go list and go mod download run only the toolchain.
var fetchCommands = map[string][][]string{
	"go": {{"build"}, {"list"}, {"mod", "download"}, {"version"}, {"env"}},
	"gh": {{"release", "download"}},
}

// fetchExtras are the variables UseFetchToolEnv lets a test add. Others,
// such as CC, name a program go build runs.
var fetchExtras = []string{"CGO_ENABLED", "GOOS", "GOARCH", "GOFLAGS"}

// runsAProgram reports whether arg, a command-line argument or a GOFLAGS
// field, is go's -exec or -toolexec, in either spelling, with or without a
// value: each has go run a program of the caller's.
func runsAProgram(arg string) bool {
	flag := strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-")
	return flag != arg && (strings.HasPrefix(flag, "exec") || strings.HasPrefix(flag, "toolexec"))
}

// checkFetchCommand returns an error unless cmd is one of fetchCommands,
// with no argument that has go run a program, and extra adds only
// fetchExtras, with no GOFLAGS that does.
func checkFetchCommand(cmd *exec.Cmd, extra []string) error {
	if cmd == nil || len(cmd.Args) == 0 {
		return errors.New("testenv: UseFetchToolEnv needs a command")
	}
	tool := ""
	for _, name := range []string{cmd.Path, cmd.Args[0]} {
		base := strings.TrimSuffix(filepath.Base(name), ".exe")
		if _, ok := fetchCommands[base]; !ok || (tool != "" && base != tool) {
			return fmt.Errorf("testenv: the fetch-tool environment is for go and gh alone, not %q (#3235)", name)
		}
		tool = base
	}
	args := cmd.Args[1:]
	if !slices.ContainsFunc(fetchCommands[tool], func(sub []string) bool {
		return len(args) >= len(sub) && slices.Equal(args[:len(sub)], sub)
	}) {
		return fmt.Errorf("testenv: the fetch-tool environment is for %s, not %q (#3235)", fetchCommandNames(), cmd.Args)
	}
	if i := slices.IndexFunc(args, runsAProgram); i >= 0 {
		return fmt.Errorf("testenv: the fetch-tool environment runs no program of the test's, as %q would (#3235)", args[i])
	}
	for _, kv := range extra {
		name, value, _ := strings.Cut(kv, "=")
		if !slices.Contains(fetchExtras, name) {
			return fmt.Errorf("testenv: the fetch-tool environment adds only %v, not %q (#3235)", fetchExtras, name)
		}
		if name == "GOFLAGS" && slices.ContainsFunc(strings.Fields(value), runsAProgram) {
			return fmt.Errorf("testenv: the fetch-tool environment runs no program of the test's, as GOFLAGS %q would (#3235)", value)
		}
	}
	return nil
}

// fetchCommandNames lists fetchCommands, as "go build, …".
func fetchCommandNames() string {
	var names []string
	for _, tool := range []string{"go", "gh"} {
		for _, sub := range fetchCommands[tool] {
			names = append(names, tool+" "+strings.Join(sub, " "))
		}
	}
	return strings.Join(names, ", ")
}

// UseFetchToolEnv gives cmd, a go or gh command a test runs, the network
// block's one exemption (#3235): the environment with each of the block's
// variables as the test binary was started with it, a developer's proxy
// restored and an unset one left unset, then extra. Under a real-AWS opt-in,
// or before Isolate, the block is off, and it is os.Environ() as it is, then
// extra. It refuses any command but go build, go list, go mod download,
// go version, go env and gh release download; an argument -exec or
// -toolexec, or a GOFLAGS that has one; and an extra variable other than
// CGO_ENABLED, GOOS, GOARCH and GOFLAGS. Each of those would run a program
// of the test's with the real proxies. Give its environment to nothing
// else, as a copy of cmd.Env or otherwise (TestChildEnvsComeFromTheEnvironment
// fails on that).
func UseFetchToolEnv(cmd *exec.Cmd, extra ...string) error {
	if err := checkFetchCommand(cmd, extra); err != nil {
		return err
	}
	env := append(fetchToolEnv(), extra...)
	for _, kv := range env {
		if value, ok := strings.CutPrefix(kv, "GOFLAGS="); ok && slices.ContainsFunc(strings.Fields(value), runsAProgram) {
			return fmt.Errorf("testenv: the fetch-tool environment runs no program of the test's, as GOFLAGS %q would (#3235)", value)
		}
	}
	cmd.Env = env
	return nil
}

// fetchToolEnv is os.Environ() with the block's variables as the test binary
// was started with them.
func fetchToolEnv() []string {
	env := os.Environ()
	if networkOriginals == nil {
		return env
	}
	env = slices.DeleteFunc(env, func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return isNetworkVar(name)
	})
	for _, name := range networkVars() {
		if o := networkOriginals[name]; o.set {
			env = append(env, name+"="+o.value)
		}
	}
	return env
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
