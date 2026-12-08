package manifest

import (
	"context"
	"errors"
	"testing"
	"time"
)

// restoreDeadline bounds each test restore made with restoreCtx. It is about
// six times the slowest of them under -race (7.7 s), and short enough that
// a change that leaves frame groups waiting for good, which reaches up to 14
// restores, fails by those tests' names inside CI's 15 minute timeout.
// heapDeadline bounds the heap tests' restores, of up to 1.2 GB.
const (
	restoreDeadline = 45 * time.Second
	heapDeadline    = 5 * time.Minute
)

// restoreCtx is the context a test restore runs in (#2033 review round 2,
// Low 1). A frame group waits for room in the restore's buffer cap, and a
// change that breaks a wake-up or an admission makes it wait for good. A
// restore with no deadline then hung the package until its timeout, which
// named whichever test was running, not what broke. With a deadline, each
// waiting group gives up, and the test fails by its name.
func restoreCtx(t testing.TB) context.Context {
	t.Helper()
	return deadlineCtx(t, restoreDeadline)
}

// heapCtx is restoreCtx for a heap test's restore.
func heapCtx(t testing.TB) context.Context {
	t.Helper()
	return deadlineCtx(t, heapDeadline)
}

// deadlineCtx is a context that ends after d, or when the test does. A test
// whose context ended by its deadline fails, saying so, even when it asserts
// nothing that a restore cut short would break.
func deadlineCtx(t testing.TB, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	t.Cleanup(func() { // runs before cancel, the cleanups being last in, first out
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Errorf("a restore ran past its %v deadline: a frame group waited for room for good", d)
		}
	})
	return ctx
}
