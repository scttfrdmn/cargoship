package testenv

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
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
	wantProxy    = "http://127.0.0.1:9"
	wantNoProxy  = "localhost,127.0.0.1,::1"
	wantEndpoint = "http://127.0.0.1:1"
)

// networkVars are the variables the network block sets, or leaves alone.
var networkVars = []string{"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "AWS_ENDPOINT_URL"}

// allProxyVars are every spelling of the proxy variables net/http reads.
var allProxyVars = []string{"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "https_proxy", "http_proxy", "no_proxy"}

// networkCases are the environments TestIsolateNetworkVars starts a fresh
// test binary in, and the network variables each must hold after Isolate.
// A name missing from env is unset in the child; one missing from want must
// be unset after Isolate.
var networkCases = []struct {
	name  string
	optIn bool
	env   map[string]string
	want  map[string]string
}{
	{
		name: "no opt-in, none set",
		want: map[string]string{
			"HTTPS_PROXY": wantProxy, "HTTP_PROXY": wantProxy, "NO_PROXY": wantNoProxy,
			"AWS_ENDPOINT_URL": wantEndpoint,
		},
	},
	{
		// A developer's proxy, and a NO_PROXY that would exempt AWS, are
		// replaced. An endpoint a TestMain or the developer set is kept.
		name: "no opt-in, a developer's proxy, NO_PROXY and endpoint",
		env: map[string]string{
			"HTTPS_PROXY": "http://proxy.example.com:3128", "HTTP_PROXY": "http://proxy.example.com:3128",
			"NO_PROXY": ".amazonaws.com,192.0.2.1", "AWS_ENDPOINT_URL": "http://127.0.0.1:4566",
		},
		want: map[string]string{
			"HTTPS_PROXY": wantProxy, "HTTP_PROXY": wantProxy, "NO_PROXY": wantNoProxy,
			"AWS_ENDPOINT_URL": "http://127.0.0.1:4566",
		},
	},
	{
		name:  "opt-in, all set",
		optIn: true,
		env: map[string]string{
			"HTTPS_PROXY": "http://proxy.example.com:3128", "HTTP_PROXY": "http://proxy.example.com:8080",
			"NO_PROXY": ".internal.example.com", "AWS_ENDPOINT_URL": "https://s3.example.com",
		},
		want: map[string]string{
			"HTTPS_PROXY": "http://proxy.example.com:3128", "HTTP_PROXY": "http://proxy.example.com:8080",
			"NO_PROXY": ".internal.example.com", "AWS_ENDPOINT_URL": "https://s3.example.com",
		},
	},
	{
		name:  "opt-in, none set",
		optIn: true,
	},
}

// TestIsolateNetworkVars pins the network block's variables (#3235):
// without a real-AWS opt-in, Isolate points HTTPS_PROXY and HTTP_PROXY at a
// dead loopback port, NO_PROXY at loopback alone, and AWS_ENDPOINT_URL, when
// unset, at a dead loopback address; with one, it leaves all four as they
// were. Isolate runs once per process, so each case runs in a fresh one. No
// case makes a request.
func TestIsolateNetworkVars(t *testing.T) {
	if c := os.Getenv("TESTENV_NETVARS_CHILD"); c != "" {
		i, err := strconv.Atoi(c)
		if err != nil || i < 0 || i >= len(networkCases) {
			t.Fatalf("TESTENV_NETVARS_CHILD=%q names no case", c)
		}
		Isolate()
		if got := RealAWS(); got != networkCases[i].optIn {
			t.Fatalf("RealAWS() = %v in a child started with opt-in %v", got, networkCases[i].optIn)
		}
		for _, name := range networkVars {
			got, ok := os.LookupEnv(name)
			want, wantSet := networkCases[i].want[name]
			switch {
			case wantSet && (!ok || got != want):
				t.Errorf("%s = %q (set %v) after Isolate, want %q", name, got, ok, want)
			case !wantSet && ok:
				t.Errorf("%s = %q after Isolate, want it unset", name, got)
			}
		}
		return
	}
	for i, tc := range networkCases {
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

// TestIsolateBlocksTheNetwork pins #3235: without a real-AWS opt-in, a
// request a test binary makes to a host outside loopback fails at a dead
// proxy on loopback, before any DNS lookup or TLS handshake, whatever
// endpoint a test sets, clears or forgets; a request to a server of the
// test's own on loopback still goes through. It checks net/http's default
// transport and the AWS SDK's; pkg/aws/config checks the one cargoship
// builds for S3. net/http reads the proxy variables once per process, so
// this runs in a fresh one, started with a NO_PROXY that exempts the target,
// as a developer's might.
//
// The request goes to 192.0.2.1 (TEST-NET-1, which never routes), so even on
// code without the block it reaches no host: it times out.
func TestIsolateBlocksTheNetwork(t *testing.T) {
	if os.Getenv("TESTENV_NETBLOCK_CHILD") == "1" {
		Isolate()
		checkBlocked(t)
		return
	}
	env := append(childEnv(), "TESTENV_NETBLOCK_CHILD=1",
		"NO_PROXY=192.0.2.1,.invalid", "no_proxy=*")
	runChild(t, "^TestIsolateBlocksTheNetwork$", env)
}

// checkBlocked is TestIsolateBlocksTheNetwork's child.
func checkBlocked(t *testing.T) {
	t.Helper()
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

// TestProxyTrapEnv pins the one other way a test may name the proxy
// variables (#3235): ProxyTrapEnv points them at a trap of the test's own,
// and refuses any trap not at a loopback IP address, so it can move the
// network block but never lift it.
func TestProxyTrapEnv(t *testing.T) {
	for _, trap := range []string{"http://127.0.0.1:41234", "http://127.9.9.9:8080", "http://[::1]:41234"} {
		t.Run(trap, func(t *testing.T) {
			got, err := ProxyTrapEnv(trap)
			if err != nil {
				t.Fatal(err)
			}
			want := []string{
				"HTTPS_PROXY=" + trap, "HTTP_PROXY=" + trap, "https_proxy=" + trap, "http_proxy=" + trap,
				"NO_PROXY=" + wantNoProxy, "no_proxy=" + wantNoProxy,
			}
			if !slices.Equal(got, want) {
				t.Fatalf("ProxyTrapEnv(%q) = %q, want %q", trap, got, want)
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
			if got, err := ProxyTrapEnv(trap); err == nil {
				t.Fatalf("ProxyTrapEnv(%q) = %q, want an error", trap, got)
			}
		})
	}
}

// TestGoToolEnv pins the network block's one exemption (#3235): the go
// tool's environment lacks the proxy variables Isolate sets, and keeps the
// rest.
func TestGoToolEnv(t *testing.T) {
	for _, name := range proxyVars {
		t.Setenv(name, wantProxy)
	}
	t.Setenv("TESTENV_GOTOOL_MARK", "kept")
	if runtime.GOOS != "windows" {
		t.Setenv("https_proxy", "http://proxy.example.com:3128") // the developer's own, on Unix a variable of its own
	}
	env := GoToolEnv()
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if slices.Contains(proxyVars, name) {
			t.Errorf("GoToolEnv() holds %s", kv)
		}
	}
	for _, want := range []string{"TESTENV_GOTOOL_MARK=kept", "PATH=" + os.Getenv("PATH")} {
		if !slices.Contains(env, want) {
			t.Errorf("GoToolEnv() lacks %s", want)
		}
	}
	if runtime.GOOS != "windows" && !slices.Contains(env, "https_proxy=http://proxy.example.com:3128") {
		t.Error("GoToolEnv() dropped the developer's own https_proxy")
	}
}

// TestProxyTrapEnvSendsToTheTrap shows ProxyTrapEnv's entries send a Go
// program's requests bound off loopback to the trap, and its requests to
// loopback straight there: a misspelt variable, or a NO_PROXY that covers the
// target, would let a request go direct and fail this. The child is started
// with the entries and runs no Isolate, as a released binary the fixture
// generator runs (tests/e2e) doesn't. Its targets are on 192.0.2.1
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
	trap, err := ProxyTrapEnv("http://" + ln.Addr().String())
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
