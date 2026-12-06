// Package testutil provides testing utilities for CargoShip
package testutil

import (
	"context"
	"runtime"
	"testing"
	"time"

	"go.uber.org/goleak"
)

// LeakCheckOptions configures goroutine leak detection
type LeakCheckOptions struct {
	// Timeout for waiting for goroutines to cleanup (default: 5s)
	Timeout time.Duration
	// IgnorePatterns are function patterns to ignore in leak detection
	IgnorePatterns []string
	// RequireCleanup fails test if goroutines don't cleanup within timeout
	RequireCleanup bool
}

// DefaultLeakCheckOptions returns sensible defaults for leak checking
func DefaultLeakCheckOptions() LeakCheckOptions {
	return LeakCheckOptions{
		Timeout:        5 * time.Second,
		RequireCleanup: true,
		IgnorePatterns: []string{
			// Common goroutines that are expected to leak in tests
			"go.opencensus.io/stats/view.(*worker).start",
			"github.com/aws/aws-sdk-go-v2/internal/shareddefaults.init",
		},
	}
}

// WithLeakCheck wraps a test function with goroutine leak detection
func WithLeakCheck(t *testing.T, opts LeakCheckOptions, testFunc func(t *testing.T)) {
	t.Helper()

	if opts.Timeout == 0 {
		opts = DefaultLeakCheckOptions()
	}

	// Build goleak options
	var goleakOpts []goleak.Option
	for _, pattern := range opts.IgnorePatterns {
		goleakOpts = append(goleakOpts, goleak.IgnoreTopFunction(pattern))
	}
	// Snapshot goroutines that exist before the test starts (e.g. TestMain-level
	// Substrate server goroutines) so they are not reported as leaks.
	goleakOpts = append(goleakOpts, goleak.IgnoreCurrent())

	defer goleak.VerifyNone(t, goleakOpts...)

	// Record initial goroutine count for debugging
	beforeCount := runtime.NumGoroutine()
	t.Logf("Goroutines before test: %d", beforeCount)

	// Run the actual test
	testFunc(t)

	// Give some time for cleanup if required
	if opts.RequireCleanup {
		// Wait a bit for cleanup
		time.Sleep(50 * time.Millisecond)

		afterCount := runtime.NumGoroutine()
		t.Logf("Goroutines after test: %d", afterCount)

		if afterCount > beforeCount {
			t.Logf("Warning: %d more goroutines after test (%d vs %d)",
				afterCount-beforeCount, afterCount, beforeCount)
		}
	}
}

// TestWithGoroutine helps test functions that spawn goroutines with proper cleanup validation
func TestWithGoroutine(t *testing.T, goroutineFunc func(ctx context.Context)) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		goroutineFunc(ctx)
	}()

	// Give the goroutine time to start
	time.Sleep(10 * time.Millisecond)

	// Cancel context
	cancel()

	// Wait for goroutine to finish or timeout
	select {
	case <-done:
		// Good - goroutine stopped
		t.Logf("Goroutine completed successfully")
	case <-time.After(5 * time.Second):
		t.Fatal("Goroutine did not stop within timeout after context cancellation")
	}
}

// SkipIfShort skips a test in short mode with a descriptive message
func SkipIfShort(t *testing.T, reason string) {
	t.Helper()
	if testing.Short() {
		t.Skipf("Skipping %s in short mode: %s", t.Name(), reason)
	}
}

// RequireNoGoroutineLeak fails t if the test leaves running a goroutine that
// wasn't running when it called RequireNoGoroutineLeak. Call it first in the
// test: it records the goroutines running now and checks when the test ends,
// after the test's own cleanups (an httptest server's Close, say), retrying
// while goroutines are still exiting. It used to check when it returned, at the
// start of the test, so it flagged what earlier tests had left and never saw
// what the test leaked.
//
// An idle keep-alive connection in an HTTP transport's pool isn't a leak, so
// its net/http persistConn read and write loops are ignored. Don't use it in a
// parallel test: goleak can't tell which test started a goroutine.
func RequireNoGoroutineLeak(t *testing.T) {
	t.Helper()
	opts := notLeaks()
	// Cleanups run last-registered first, so registering this before the test
	// registers any of its own makes it run after them.
	t.Cleanup(func() {
		t.Helper()
		goleak.VerifyNone(t, opts...)
	})
}

// notLeaks are the goroutines RequireNoGoroutineLeak and
// BenchmarkNoGoroutineLeak don't count as leaks. It snapshots the goroutines
// running now, so call it before the code under check starts any.
func notLeaks() []goleak.Option {
	return []goleak.Option{
		// Running before the test or benchmark (an earlier test's idle
		// keep-alives, say, or the testing package's own), so not its leak.
		goleak.IgnoreCurrent(),
		// Ignore common AWS SDK goroutines that may not cleanup immediately
		goleak.IgnoreTopFunction("go.opencensus.io/stats/view.(*worker).start"),
		goleak.IgnoreTopFunction("github.com/aws/aws-sdk-go-v2/internal/shareddefaults.init"),
		// Ignore CloudWatch metrics publisher goroutine
		goleak.IgnoreTopFunction("github.com/scttfrdmn/cargoship/pkg/aws/metrics.(*CloudWatchPublisher).startFlushTimer.func1"),
		// An idle keep-alive connection in a transport's pool. Any function, not
		// the top one: an idle read loop waits in internal/poll, which is on top.
		goleak.IgnoreAnyFunction("net/http.(*persistConn).readLoop"),
		goleak.IgnoreAnyFunction("net/http.(*persistConn).writeLoop"),
	}
}

// BenchmarkNoGoroutineLeak runs benchFunc and fails b if benchFunc leaves
// running a goroutine that wasn't running when BenchmarkNoGoroutineLeak was
// called. It ignores what RequireNoGoroutineLeak ignores, idle keep-alive
// connections included.
//
// It used to take no snapshot, so it flagged every goroutine running when
// benchFunc returned (#1599). That included the testing package's own
// goroutine running the benchmark, so it failed every benchmark, and anything
// an earlier test or benchmark left running.
func BenchmarkNoGoroutineLeak(b *testing.B, benchFunc func(b *testing.B)) {
	b.Helper()

	opts := notLeaks() // before benchFunc starts anything
	defer goleak.VerifyNone(&testingTB{b}, opts...)

	benchFunc(b)
}

// testingTB adapts testing.B to testing.TB interface for goleak
type testingTB struct {
	*testing.B
}

func (tb *testingTB) Fatalf(format string, args ...interface{}) {
	tb.B.Fatalf(format, args...)
}
