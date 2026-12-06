package testutil

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestDefaultLeakCheckOptions(t *testing.T) {
	opts := DefaultLeakCheckOptions()
	if opts.Timeout != 5*time.Second {
		t.Errorf("Timeout = %v, want 5s", opts.Timeout)
	}
	if !opts.RequireCleanup {
		t.Error("RequireCleanup = false, want true")
	}
	if len(opts.IgnorePatterns) == 0 {
		t.Error("IgnorePatterns is empty, want at least one pattern")
	}
}

func TestSkipIfShort(t *testing.T) {
	// Not in short mode here, so SkipIfShort should not skip.
	SkipIfShort(t, "test description")
}

func TestWithLeakCheck(t *testing.T) {
	ran := false
	WithLeakCheck(t, DefaultLeakCheckOptions(), func(t *testing.T) {
		ran = true
	})
	if !ran {
		t.Error("testFunc was not called")
	}
}

func TestWithLeakCheck_ZeroTimeout(t *testing.T) {
	// Zero timeout should use defaults without panicking.
	WithLeakCheck(t, LeakCheckOptions{}, func(t *testing.T) {})
}

func TestRequireNoGoroutineLeak(t *testing.T) {
	// Should not report a leak when no goroutines are spawned.
	RequireNoGoroutineLeak(t)
}

func TestTestWithGoroutine(t *testing.T) {
	started := make(chan struct{})
	TestWithGoroutine(t, func(ctx context.Context) {
		close(started)
		<-ctx.Done()
	})
	select {
	case <-started:
	default:
		t.Error("goroutine did not start")
	}
}

// leakScenarioEnv names the scenario TestRequireNoGoroutineLeakScenario plays
// when this test binary re-runs itself. Unset, that test skips.
const leakScenarioEnv = "CARGOSHIP_LEAKCHECK_SCENARIO"

// TestRequireNoGoroutineLeak_ChecksTheTest pins that RequireNoGoroutineLeak
// checks the goroutines the test leaves running, not the ones running before it
// started. It used to defer goleak.VerifyNone inside the helper, so the check
// ran when the helper returned, at the start of the test. It flagged the idle
// HTTPS keep-alives earlier tests' real-AWS clients left in their pools (the
// v0.51.0 real-AWS lane), and it never saw a goroutine the test leaked.
// goleak reports through t.Error, so each scenario runs in a child process.
func TestRequireNoGoroutineLeak_ChecksTheTest(t *testing.T) {
	for _, tc := range []struct {
		scenario string
		wantLeak bool
	}{
		{"started_before", false},   // an earlier test's goroutine, still running
		{"keepalive_before", false}, // an earlier test's idle keep-alive connection
		{"keepalive_during", false}, // the test's own idle keep-alive: pooled, not leaked
		{"leaked_during", true},     // the test starts a goroutine and leaves it running
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestRequireNoGoroutineLeakScenario$", "-test.count=1", "-test.v")
			cmd.Env = append(os.Environ(), leakScenarioEnv+"="+tc.scenario)
			out, err := cmd.CombinedOutput()
			if !strings.Contains(string(out), "--- PASS: TestRequireNoGoroutineLeakScenario") &&
				!strings.Contains(string(out), "--- FAIL: TestRequireNoGoroutineLeakScenario") {
				t.Fatalf("the scenario didn't run (%v):\n%s", err, out)
			}
			flagged := strings.Contains(string(out), "found unexpected goroutines")
			switch {
			case tc.wantLeak && (err == nil || !flagged):
				t.Errorf("a goroutine the test left running wasn't flagged (%v):\n%s", err, out)
			case !tc.wantLeak && (err != nil || flagged):
				t.Errorf("flagged goroutines the test didn't leak (%v):\n%s", err, out)
			}
		})
	}
}

// TestRequireNoGoroutineLeakScenario plays one scenario of
// TestRequireNoGoroutineLeak_ChecksTheTest, in a child process. Nothing stops
// the goroutines it starts: stopping them would hide them from the check, and
// the process exits when the test ends.
func TestRequireNoGoroutineLeakScenario(t *testing.T) {
	scenario := os.Getenv(leakScenarioEnv)
	if scenario == "" {
		t.Skip("run in a child process by TestRequireNoGoroutineLeak_ChecksTheTest")
	}
	stop := make(chan struct{})
	switch scenario {
	case "started_before":
		go func() { <-stop }()
		RequireNoGoroutineLeak(t)
	case "keepalive_before":
		getKeepAlive(t, keepAliveServer(t))
		RequireNoGoroutineLeak(t)
	case "keepalive_during":
		url := keepAliveServer(t) // the server stands in for S3, outside the test
		RequireNoGoroutineLeak(t)
		getKeepAlive(t, url)
	case "leaked_during":
		RequireNoGoroutineLeak(t)
		go func() { <-stop }()
	default:
		t.Fatalf("unknown scenario %q", scenario)
	}
}

// keepAliveServer serves HTTP/1.1 on one goroutine, which it starts now. It
// answers each request on a connection and waits for the next, so a client's
// connection stays open and idle in its transport's pool, as one to S3 does.
// It returns the server's URL.
func keepAliveServer(t testing.TB) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			br := bufio.NewReader(c)
			for {
				req, err := http.ReadRequest(br)
				if err != nil {
					break
				}
				_, _ = io.Copy(io.Discard, req.Body)
				_ = req.Body.Close()
				if _, err := io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"); err != nil {
					break
				}
			}
			_ = c.Close()
		}
	}()
	return "http://" + ln.Addr().String()
}

// getKeepAlive makes one request with a client of its own and reads the whole
// response, which leaves the connection idle in the client's pool: its
// persistConn readLoop and writeLoop goroutines keep running.
func getKeepAlive(t testing.TB, url string) {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{}}
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}

// TestBenchmarkNoGoroutineLeak_ChecksTheBenchmark pins that
// BenchmarkNoGoroutineLeak checks the goroutines the benchmark leaves running,
// not the ones running before it started (#1599), as
// TestRequireNoGoroutineLeak_ChecksTheTest pins for RequireNoGoroutineLeak.
// It took no snapshot, so it flagged every goroutine running when the
// benchmark ended. That included the testing package's own goroutine running
// the benchmark, so it failed every benchmark, as well as an earlier
// benchmark's goroutines and an idle keep-alive connection in a client's pool.
// goleak reports through b.Error, so each scenario runs in a child process.
func TestBenchmarkNoGoroutineLeak_ChecksTheBenchmark(t *testing.T) {
	for _, tc := range []struct {
		scenario string
		wantLeak bool
	}{
		{"started_before", false},   // an earlier benchmark's goroutine, still running
		{"keepalive_before", false}, // an earlier benchmark's idle keep-alive connection
		{"keepalive_during", false}, // the benchmark's own idle keep-alive: pooled, not leaked
		{"leaked_during", true},     // the benchmark starts a goroutine and leaves it running
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^$", "-test.bench=^BenchmarkNoGoroutineLeakScenario$", "-test.benchtime=1x", "-test.count=1")
			cmd.Env = append(os.Environ(), leakScenarioEnv+"="+tc.scenario)
			out, err := cmd.CombinedOutput()
			if !strings.Contains(string(out), "BenchmarkNoGoroutineLeakScenario") {
				t.Fatalf("the scenario didn't run (%v):\n%s", err, out)
			}
			flagged := strings.Contains(string(out), "found unexpected goroutines")
			switch {
			case tc.wantLeak && (err == nil || !flagged):
				t.Errorf("a goroutine the benchmark left running wasn't flagged (%v):\n%s", err, out)
			case !tc.wantLeak && (err != nil || flagged):
				t.Errorf("flagged goroutines the benchmark didn't leak (%v):\n%s", err, out)
			}
		})
	}
}

// BenchmarkNoGoroutineLeakScenario plays one scenario of
// TestBenchmarkNoGoroutineLeak_ChecksTheBenchmark, in a child process. As in
// TestRequireNoGoroutineLeakScenario, nothing stops the goroutines it starts.
func BenchmarkNoGoroutineLeakScenario(b *testing.B) {
	scenario := os.Getenv(leakScenarioEnv)
	if scenario == "" {
		b.Skip("run in a child process by TestBenchmarkNoGoroutineLeak_ChecksTheBenchmark")
	}
	stop := make(chan struct{})
	switch scenario {
	case "started_before":
		go func() { <-stop }()
		BenchmarkNoGoroutineLeak(b, func(*testing.B) {})
	case "keepalive_before":
		getKeepAlive(b, keepAliveServer(b))
		BenchmarkNoGoroutineLeak(b, func(*testing.B) {})
	case "keepalive_during":
		url := keepAliveServer(b) // the server stands in for S3, outside the benchmark
		BenchmarkNoGoroutineLeak(b, func(b *testing.B) { getKeepAlive(b, url) })
	case "leaked_during":
		BenchmarkNoGoroutineLeak(b, func(*testing.B) { go func() { <-stop }() })
	default:
		b.Fatalf("unknown scenario %q", scenario)
	}
}
