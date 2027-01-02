package testenv

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
)

// The network block's values, as the rules on #3235 fix them. They are
// spelt out here rather than taken from the code, so the test pins them.
const (
	wantProxy   = "http://127.0.0.1:9"
	wantNoProxy = "localhost,127.0.0.1,::1"
)

// allProxyVars are every spelling of the proxy variables: net/http reads the
// upper-case ones first, and Python, botocore and curl the lower-case ones.
var allProxyVars = []string{"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "https_proxy", "http_proxy", "no_proxy"}

// proxyNames are the spellings the block sets: every one, but on Windows,
// whose variable names are case-insensitive, the upper-case ones alone.
func proxyNames() []string {
	if runtime.GOOS == "windows" {
		return allProxyVars[:3]
	}
	return allProxyVars
}

// onThisOS is m without the lower-case spellings on Windows, where they
// name the same variables as the upper-case ones.
func onThisOS(m map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		if runtime.GOOS != "windows" || k == strings.ToUpper(k) {
			out[k] = v
		}
	}
	return out
}

// blockedVars are the proxy variables as the block sets them.
func blockedVars() map[string]string {
	m := map[string]string{}
	for _, name := range proxyNames() {
		m[name] = wantProxy
		if strings.EqualFold(name, "NO_PROXY") {
			m[name] = wantNoProxy
		}
	}
	return m
}

// with is m with the entries of more added.
func with(m map[string]string, more map[string]string) map[string]string {
	out := maps.Clone(m)
	maps.Copy(out, more)
	return out
}

// developerProxies are a developer's own proxy variables, in both cases,
// with a no_proxy that would exempt AWS.
var developerProxies = map[string]string{
	"HTTPS_PROXY": "http://proxy.example.com:3128", "HTTP_PROXY": "http://proxy.example.com:8080",
	"NO_PROXY": ".amazonaws.com,192.0.2.1", "https_proxy": "http://lower.example.com:3128",
	"http_proxy": "http://lower.example.com:8080", "no_proxy": ".amazonaws.com",
}

// networkCase is an environment TestIsolateNetworkVars starts a fresh test
// binary in, and the network variables it must hold after Isolate. A name
// missing from env is unset in the child; one missing from want must be
// unset after Isolate.
type networkCase struct {
	name  string
	optIn bool
	env   map[string]string
	want  map[string]string
}

// networkCases are TestIsolateNetworkVars's cases.
func networkCases() []networkCase {
	endpoint := map[string]string{"AWS_ENDPOINT_URL": "http://127.0.0.1:4566"}
	return []networkCase{
		// Isolate makes up no endpoint: one would put every test on the
		// emulator's code path without its asking.
		{name: "no opt-in, none set", want: blockedVars()},
		// A developer's proxies, and a NO_PROXY or no_proxy that would exempt
		// AWS, are replaced. An endpoint a TestMain or the developer set is
		// kept.
		{
			name: "no opt-in, a developer's proxies and endpoint",
			env:  onThisOS(with(developerProxies, endpoint)),
			want: with(blockedVars(), endpoint),
		},
		{
			name:  "opt-in, all set",
			optIn: true,
			env:   onThisOS(with(developerProxies, endpoint)),
			want:  onThisOS(with(developerProxies, endpoint)),
		},
		{name: "opt-in, none set", optIn: true},
	}
}

// TestIsolateNetworkVars pins the network block's variables (#3235):
// without a real-AWS opt-in, Isolate points HTTPS_PROXY and HTTP_PROXY, and
// on Unix https_proxy and http_proxy, at a dead loopback port, and NO_PROXY
// (and no_proxy) at loopback alone, and leaves AWS_ENDPOINT_URL as it was;
// with one, it leaves them all as they were. Isolate runs once per process,
// so each case runs in a fresh one. No case makes a request.
func TestIsolateNetworkVars(t *testing.T) {
	cases := networkCases()
	checked := append(slices.Clone(proxyNames()), "AWS_ENDPOINT_URL")
	if c := os.Getenv("TESTENV_NETVARS_CHILD"); c != "" {
		i, err := strconv.Atoi(c)
		if err != nil || i < 0 || i >= len(cases) {
			t.Fatalf("TESTENV_NETVARS_CHILD=%q names no case", c)
		}
		Isolate()
		if got := RealAWS(); got != cases[i].optIn {
			t.Fatalf("RealAWS() = %v in a child started with opt-in %v", got, cases[i].optIn)
		}
		for _, name := range checked {
			got, ok := os.LookupEnv(name)
			want, wantSet := cases[i].want[name]
			switch {
			case wantSet && (!ok || got != want):
				t.Errorf("%s = %q (set %v) after Isolate, want %q", name, got, ok, want)
			case !wantSet && ok:
				t.Errorf("%s = %q after Isolate, want it unset", name, got)
			}
		}
		return
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := append(childEnv(), "TESTENV_NETVARS_CHILD="+strconv.Itoa(i))
			for k, v := range tc.env {
				env = append(env, k+"="+v)
			}
			if tc.optIn {
				env = append(env, "CARGOSHIP_ENABLE_MULTIREGION_TESTS=1")
			}
			runChild(t, "^TestIsolateNetworkVars$", env)
		})
	}
}

// TestRunGoKeepsTheBlock pins that the go command a test runs has no
// exemption from the network block (#3249 round 3, on #3235): RunGo gives it
// the block's proxy variables, not the ones the test binary was started with
// (a developer's among them), then GOPROXY=off and GOFLAGS=-mod=readonly
// over the inherited ones, so it fetches nothing. With a real-AWS opt-in the
// block is off, and the proxy variables are as the test binary was started
// with them. Isolate runs once per process, so each case runs in a fresh
// one, with a stand-in go first on PATH that records its environment and
// runs nothing.
func TestRunGoKeepsTheBlock(t *testing.T) {
	given := onThisOS(map[string]string{
		"HTTPS_PROXY": "http://proxy.example.com:3128", "https_proxy": "http://lower.example.com:3128",
		"NO_PROXY": ".corp.example.com",
	}) // HTTP_PROXY, http_proxy and no_proxy unset
	if c := os.Getenv("TESTENV_RUNGO_CHILD"); c != "" {
		Isolate()
		if _, err := RunGo(context.Background(), t.TempDir(), []string{"CGO_ENABLED=0"}, "build", "."); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(os.Getenv("TESTENV_STAND_IN_GO_ENV"))
		if err != nil {
			t.Fatalf("the stand-in go didn't run: %v", err)
		}
		got := map[string]string{}
		for _, line := range strings.Split(string(data), "\n") {
			if k, v, ok := strings.Cut(line, "="); ok {
				got[k] = v
			}
		}
		for name, want := range map[string]string{"GOPROXY": "off", "GOFLAGS": "-mod=readonly", "CGO_ENABLED": "0"} {
			if got[name] != want {
				t.Errorf("%s = %q in go's environment; want %q", name, got[name], want)
			}
		}
		want := blockedVars()
		if c == "opt-in" {
			want = given
		}
		for _, name := range proxyNames() {
			v, set := got[name]
			w, wantSet := want[name]
			if set != wantSet || v != w {
				t.Errorf("%s = %q (set %v) in go's environment; want %q (set %v)", name, v, set, w, wantSet)
			}
		}
		return
	}
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in go is a shell script")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte("#!/bin/sh\nenv > \"$TESTENV_STAND_IN_GO_ENV\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"no opt-in", "opt-in"} {
		t.Run(mode, func(t *testing.T) {
			env := append(childEnv(), "TESTENV_RUNGO_CHILD="+mode,
				"TESTENV_STAND_IN_GO_ENV="+filepath.Join(t.TempDir(), "go-env"),
				"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
				"GOPROXY=https://proxy.example.com", "GOFLAGS=-mod=mod")
			for k, v := range given {
				env = append(env, k+"="+v)
			}
			if mode == "opt-in" {
				env = append(env, "CARGOSHIP_ENABLE_MULTIREGION_TESTS=1")
			}
			runChild(t, "^TestRunGoKeepsTheBlock$", env)
		})
	}
}

// TestRunGoNamesAColdModuleCache pins that a go command that needs a module
// the cache lacks fails with ErrColdModuleCache, which says what to run
// before the tests, not with go's words alone (#3249 round 3). The module is
// example.com/cold, which no cache holds, and with GOPROXY=off go looks
// nowhere else, so nothing is fetched. go list -e reports it in its output
// and exits 0; RunGo names that the same. Any other failure is go's own.
func TestRunGoNamesAColdModuleCache(t *testing.T) {
	Isolate()
	write := func(dir string, files map[string]string) {
		t.Helper()
		for name, src := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cold := t.TempDir()
	write(cold, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.21\n\nrequire example.com/cold v1.0.0\n",
		"go.sum": "example.com/cold v1.0.0 h1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\n" +
			"example.com/cold v1.0.0/go.mod h1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\n",
		"m.go": "package m\n\nimport _ \"example.com/cold\"\n",
	})
	for _, args := range [][]string{{"build", "./..."}, {"list", "-e", "-json", "./..."}} {
		if _, err := RunGo(ctx, cold, nil, args...); !errors.Is(err, ErrColdModuleCache) {
			t.Errorf("RunGo(go %s) on a module the cache lacks = %v; want ErrColdModuleCache", strings.Join(args, " "), err)
		}
	}
	bad := t.TempDir()
	write(bad, map[string]string{
		"go.mod": "module example.com/bad\n\ngo 1.21\n",
		"bad.go": "package bad\n\nfunc {\n",
	})
	if _, err := RunGo(ctx, bad, nil, "build", "./..."); err == nil || errors.Is(err, ErrColdModuleCache) || !strings.Contains(err.Error(), "bad.go") {
		t.Errorf("RunGo(go build) on a syntax error = %v; want go's own error, naming bad.go", err)
	}
}

// TestIsolateBlocksTheNetwork pins #3235: without a real-AWS opt-in, a
// request a test binary makes to a host outside loopback fails at a dead
// proxy on loopback, before any DNS lookup or TLS handshake, whatever
// endpoint a test sets, clears or forgets; a request to a server of the
// test's own on loopback still goes through. It checks net/http's default
// transport and the AWS SDK's; pkg/aws/config checks the one cargoship
// builds for S3. net/http reads the proxy variables once per process, so
// this runs in a fresh one, started with a NO_PROXY that exempts the target,
// and, on Unix, a no_proxy that exempts AWS and an https_proxy off loopback,
// as a developer's might; the lower-case ones are what Python, botocore and
// curl read first.
//
// The request goes to 192.0.2.1 (TEST-NET-1, which never routes), so even on
// code without the block it reaches no host: it times out. The developer's
// https_proxy is on TEST-NET-1 too.
func TestIsolateBlocksTheNetwork(t *testing.T) {
	if os.Getenv("TESTENV_NETBLOCK_CHILD") == "1" {
		Isolate()
		checkBlocked(t)
		return
	}
	env := append(childEnv(), "TESTENV_NETBLOCK_CHILD=1", "NO_PROXY=192.0.2.1,.invalid")
	if runtime.GOOS != "windows" {
		env = append(env, "no_proxy=.amazonaws.com", "https_proxy=http://192.0.2.2:3128")
	}
	runChild(t, "^TestIsolateBlocksTheNetwork$", env)
}

// checkBlocked is TestIsolateBlocksTheNetwork's child.
func checkBlocked(t *testing.T) {
	t.Helper()
	for name, want := range blockedVars() {
		if got := os.Getenv(name); got != want {
			t.Errorf("%s = %q under Isolate, want %q", name, got, want)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "loopback ok")
	}))
	defer srv.Close()

	clients := []struct {
		name string
		do   func(*http.Request) (*http.Response, error)
	}{
		{"net/http's default transport", (&http.Client{Timeout: 10 * time.Second}).Do},
		{"the AWS SDK's default client", awshttp.NewBuildableClient().WithTimeout(10 * time.Second).Do},
	}
	for _, c := range clients {
		body, err := get(c.do, srv.URL)
		if err != nil || body != "loopback ok" {
			t.Errorf("%s: GET %s (a loopback test server) = %q, %v; want it answered", c.name, srv.URL, body, err)
		}
		// An IP literal first: without the block it goes nowhere. Only
		// once it has met the dead proxy does a name follow.
		for _, target := range []string{"http://192.0.2.1/", "https://192.0.2.1/", "https://egress-check.invalid/"} {
			_, err := get(c.do, target)
			if msg := proxyRefusal(err); msg != "" {
				t.Fatalf("%s: GET %s: %s", c.name, target, msg)
			}
			t.Logf("%s: GET %s refused: %v", c.name, target, err)
		}
	}
}

// get sends a GET to url through do and returns the body.
func get(do func(*http.Request) (*http.Response, error), url string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return string(b), err
}

// proxyRefusal is "" when err is the dead proxy's refusal: a failed dial of
// 127.0.0.1:9 that net/http reports as proxyconnect, with no DNS lookup of
// the target. Otherwise it says what err is instead.
func proxyRefusal(err error) string {
	var op *net.OpError
	var dns *net.DNSError
	switch {
	case err == nil:
		return "succeeded; want it refused by the dead proxy"
	case errors.As(err, &dns):
		return fmt.Sprintf("looked the name up (%v); want it refused by the dead proxy before any DNS", err)
	case !errors.As(err, &op) || op.Op != "proxyconnect" || !strings.Contains(err.Error(), "127.0.0.1:9"):
		return fmt.Sprintf("failed with %v; want a proxyconnect error from the dead proxy at 127.0.0.1:9", err)
	}
	return ""
}

// childEnv is this process's environment without a real-AWS opt-in, a proxy
// variable in any spelling, or AWS_ENDPOINT_URL, for a child that sets
// those it needs.
func childEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		_, optIn := realAWSOptIns[name]
		if optIn || name == "AWS_ENDPOINT_URL" || containsFold(allProxyVars, name) {
			continue
		}
		env = append(env, kv)
	}
	return env
}

// containsFold reports whether names holds name in any case.
func containsFold(names []string, name string) bool {
	for _, n := range names {
		if strings.EqualFold(n, name) {
			return true
		}
	}
	return false
}

// runChild runs this test binary's test run with env, and fails t with its
// output unless it passes.
func runChild(t *testing.T, run string, env []string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run="+run, "-test.count=1", "-test.v")
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child test binary: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "--- PASS: "+strings.Trim(run, "^$")) {
		t.Fatalf("child test binary ran no test:\n%s", out)
	}
	t.Logf("child test binary:\n%s", out)
}

// TestProxyTrapEnv pins the trap a sealed environment's proxy variables
// point at (#3235): proxyTrapEnv refuses any trap not at a loopback IP
// address, so SealedEnv can move the network block but never lift it.
func TestProxyTrapEnv(t *testing.T) {
	for _, trap := range []string{"http://127.0.0.1:41234", "http://127.9.9.9:8080", "http://[::1]:41234"} {
		t.Run(trap, func(t *testing.T) {
			got, err := proxyTrapEnv(trap)
			if err != nil {
				t.Fatal(err)
			}
			want := []string{
				"HTTPS_PROXY=" + trap, "HTTP_PROXY=" + trap, "https_proxy=" + trap, "http_proxy=" + trap,
				"NO_PROXY=" + wantNoProxy, "no_proxy=" + wantNoProxy,
			}
			if !slices.Equal(got, want) {
				t.Fatalf("proxyTrapEnv(%q) = %q, want %q", trap, got, want)
			}
		})
	}
	for _, trap := range []string{
		"http://localhost.example.com:8080", // a name, which may resolve anywhere
		"http://localhost:8080",             // a name too
		"http://[2001:db8::1]:8080",         // IPv6, not loopback
		"http://[::ffff:192.0.2.1]:8080",    // IPv4 in IPv6, not loopback
		"http://192.0.2.1:8080",             // IPv4, not loopback
		"http://0.0.0.0:8080",               // unspecified, not loopback
		"https://127.0.0.1:8080",            // not plain http
		"socks5://127.0.0.1:1080",           // not http
		"http://127.0.0.1",                  // no port
		"127.0.0.1:8080",                    // no scheme
		"",
	} {
		t.Run("refuses "+trap, func(t *testing.T) {
			if got, err := proxyTrapEnv(trap); err == nil {
				t.Fatalf("proxyTrapEnv(%q) = %q, want an error", trap, got)
			}
			if got, err := SealedEnv(t.TempDir(), "http://127.0.0.1:1", trap); err == nil {
				t.Fatalf("SealedEnv(…, %q) = %q, want an error", trap, got)
			}
		})
	}
}

// TestSealedEnv pins the one environment built from nothing a test may give
// a child: nothing of the test binary's reaches it, every proxy variable is
// at the trap, and it is the same each time.
func TestSealedEnv(t *testing.T) {
	t.Setenv("TESTENV_SEALED_MARK", "leaked")
	dir := t.TempDir()
	env, err := SealedEnv(dir, "http://127.0.0.1:4566", "http://127.0.0.1:41234")
	if err != nil {
		t.Fatal(err)
	}
	for _, kv := range env {
		if strings.HasPrefix(kv, "TESTENV_SEALED_MARK=") {
			t.Errorf("the sealed environment holds the test binary's %s", kv)
		}
	}
	for _, want := range []string{
		"PATH=/usr/bin:/bin", "AWS_ENDPOINT_URL=http://127.0.0.1:4566", "AWS_ACCESS_KEY_ID=test",
		"HTTPS_PROXY=http://127.0.0.1:41234", "https_proxy=http://127.0.0.1:41234", "no_proxy=" + wantNoProxy,
		"HOME=" + filepath.Join(dir, "home"),
	} {
		if !slices.Contains(env, want) {
			t.Errorf("the sealed environment lacks %s: %q", want, env)
		}
	}
	again, err := SealedEnv(dir, "http://127.0.0.1:4566", "http://127.0.0.1:41234")
	if err != nil || !slices.Equal(again, env) {
		t.Errorf("SealedEnv again = %q, %v; want %q", again, err, env)
	}
}

// TestEnviron pins that a child's environment with variables dropped keeps
// the network block: Environ drops none of its variables, and sets them
// again after the entries a test adds.
func TestEnviron(t *testing.T) {
	Isolate()
	t.Setenv("TESTENV_ENVIRON_MARK", "dropped")
	env := Environ(func(string) bool { return true }, "HTTPS_PROXY=http://192.0.2.1:3128", "A=1")
	last := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		last[k] = v
	}
	if _, ok := last["TESTENV_ENVIRON_MARK"]; ok {
		t.Error("Environ kept a variable drop reported")
	}
	if last["A"] != "1" {
		t.Errorf("Environ lost the added A=1: %q", env)
	}
	if RealAWS() {
		return
	}
	for name, want := range blockedVars() {
		if got := last[name]; got != want {
			t.Errorf("%s = %q, the last of it in Environ's result; want the block's %q", name, got, want)
		}
	}
}

// TestEnvironKeepsTheBlockWhenCleared pins that a child's environment from
// Environ carries the block's values even after a test clears or changes a
// proxy variable in its own process: Environ sets them from the block, not
// from the process's environment (#3235).
func TestEnvironKeepsTheBlockWhenCleared(t *testing.T) {
	Isolate()
	if RealAWS() {
		t.Skip("real-AWS opt-in set: the network block is off")
	}
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("NO_PROXY", "*")
	if runtime.GOOS != "windows" {
		t.Setenv("http_proxy", "http://proxy.example.com:3128")
	}
	last := map[string]string{}
	for _, kv := range Environ(nil) {
		k, v, _ := strings.Cut(kv, "=")
		last[k] = v
	}
	for name, want := range blockedVars() {
		if got := last[name]; got != want {
			t.Errorf("%s = %q in Environ's result after the test changed it in its own process; want the block's %q", name, got, want)
		}
	}
}

// TestProxyTrapEnvSendsToTheTrap shows proxyTrapEnv's entries send a Go
// program's requests bound off loopback to the trap, and its requests to
// loopback straight there: a misspelt variable, or a NO_PROXY that covers the
// target, would let a request go direct and fail this. The child is started
// with the entries and runs no Isolate, as a released binary the fixture
// generator runs with SealedEnv (tests/e2e) doesn't. Its targets are on 192.0.2.1
// (TEST-NET-1, which never routes), so even if the entries failed, no request
// would reach a host.
func TestProxyTrapEnvSendsToTheTrap(t *testing.T) {
	if os.Getenv("TESTENV_TRAP_CHILD") == "1" {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "loopback ok")
		}))
		defer srv.Close()
		do := (&http.Client{Timeout: 10 * time.Second}).Do
		if body, err := get(do, srv.URL); err != nil || body != "loopback ok" {
			t.Errorf("GET %s (a loopback test server) = %q, %v; want it answered", srv.URL, body, err)
		}
		for _, target := range []string{"http://192.0.2.1/", "https://192.0.2.1/"} {
			if _, err := get(do, target); err == nil {
				t.Errorf("GET %s succeeded; want the trap to refuse it", target)
			}
		}
		return
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	lines := make(chan string, 8)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			line, _ := bufio.NewReader(conn).ReadString('\n')
			lines <- strings.TrimSpace(line)
			_ = conn.Close()
		}
	}()
	trap, err := proxyTrapEnv("http://" + ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	runChild(t, "^TestProxyTrapEnvSendsToTheTrap$", append(append(childEnv(), trap...), "TESTENV_TRAP_CHILD=1"))
	_ = ln.Close()
	var got []string
	for len(lines) > 0 {
		got = append(got, <-lines)
	}
	want := []string{"GET http://192.0.2.1/ HTTP/1.1", "CONNECT 192.0.2.1:443 HTTP/1.1"}
	if !slices.Equal(got, want) {
		t.Fatalf("the trap saw %q; want %q", got, want)
	}
}
