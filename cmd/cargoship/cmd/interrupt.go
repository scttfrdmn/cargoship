package cmd

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// interruptedRun reports whether a run that caught sig (nil if none) ended as
// an interruption: a signal arrived and the run did not complete. A signal that
// lands after the final manifest is written, before the handler is released,
// doesn't undo the upload. Reporting it as interrupted exited 130 and told the
// user to --resume an upload that had completed, which the resume then refused.
func interruptedRun(sig os.Signal, result *pipeline.Result, err error) bool {
	return sig != nil && (err != nil || result == nil || !result.Success)
}

// InterruptedError reports an upload that SIGINT or SIGTERM stopped (#1244).
// The chunks it stored, its partial manifest and its local resume state are
// kept, so running the same command with --resume continues it.
type InterruptedError struct {
	Signal   os.Signal
	UploadID string
}

func (e *InterruptedError) Error() string {
	return fmt.Sprintf("upload %s interrupted by %s: the chunks stored so far and the resume state are kept; "+
		"run the same command with --resume to continue it", e.UploadID, signalName(e.Signal))
}

// ExitCode is 128 plus the signal number, the shell's convention for a
// process stopped by a signal: ExitInterrupted (130) for SIGINT and
// ExitTerminated (143) for SIGTERM.
func (e *InterruptedError) ExitCode() int {
	switch e.Signal {
	case syscall.SIGINT:
		return ExitInterrupted
	case syscall.SIGTERM:
		return ExitTerminated
	}
	if s, ok := e.Signal.(syscall.Signal); ok {
		return 128 + int(s)
	}
	return ExitError
}

func signalName(sig os.Signal) string {
	switch sig {
	case syscall.SIGINT:
		return "SIGINT"
	case syscall.SIGTERM:
		return "SIGTERM"
	}
	return sig.String()
}

// cancelOnSignal returns a context that SIGINT or SIGTERM cancels, a function
// that reports the signal that did (nil if none), and a stop function that
// releases the signals. After the first signal the default handling is back,
// so a second Ctrl-C ends the process at once if saving the resume state
// hangs. A signal delivered before stop is caught, though the handler hadn't
// taken it yet (#2038), so a caller that reads caught after stop misses none.
func cancelOnSignal(parent context.Context) (ctx context.Context, caught func() os.Signal, stop func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	return cancelOnSignals(parent, ch, func() { signal.Stop(ch) })
}

// cancelOnSignals is cancelOnSignal for the signals delivered to ch, which
// release stops delivering: signal.Stop for cancelOnSignal, and a test's own
// channel for a test.
func cancelOnSignals(parent context.Context, ch chan os.Signal, release func()) (ctx context.Context,
	caught func() os.Signal, stop func()) {
	ctx, cancel := context.WithCancel(parent)

	var mu sync.Mutex
	var got os.Signal
	record := func(sig os.Signal) {
		mu.Lock()
		defer mu.Unlock()
		if got == nil {
			got = sig
		}
	}
	done, exited := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(exited)
		select {
		case sig := <-ch:
			release()
			record(sig)
			cancel()
		case <-done:
		}
	}()

	// #2038: stop waits for the goroutine, then keeps a signal still in ch.
	// One delivered before the release but not yet taken was lost when the
	// goroutine's select picked done, or was recorded only after the caller
	// read caught, and the command exited 0 saying nothing of it. Once
	// release returns, nothing more is delivered to ch, so the drain can't
	// miss one.
	var once sync.Once
	stop = func() {
		once.Do(func() {
			release()
			close(done)
			<-exited
			select {
			case sig := <-ch:
				record(sig)
			default:
			}
			cancel()
		})
	}
	caught = func() os.Signal {
		mu.Lock()
		defer mu.Unlock()
		return got
	}
	return ctx, caught, stop
}
