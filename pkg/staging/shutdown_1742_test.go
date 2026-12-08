package staging

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// request1742 returns a staging request whose Callback counts its calls in
// calls and, given got, sends it the error it was called with.
func request1742(id string, calls *atomic.Int32, got chan<- error) *StagingRequest {
	return &StagingRequest{
		StreamID:     id,
		Reader:       strings.NewReader("cargoship-test 1742"),
		ExpectedSize: 19,
		ContentType:  "text",
		Callback: func(_ *StagedChunk, err error) {
			calls.Add(1)
			if got != nil {
				got <- err
			}
		},
	}
}

// shutDown1742 reports whether err is the buffer manager's refusal or
// failure of a request because it was shut down.
func shutDown1742(err error) bool {
	var se *StagingError
	return errors.As(err, &se) && se.Type == "shut_down"
}

// TestShutdown_FailsWhatNoWorkerTook pins the #1742 follow-up to #1991: a
// request queued when the buffer manager ends, by Shutdown or by the context
// it was started on, and that no worker took, gets an error from its
// Callback, not a wait that never ends. A request after the end is refused,
// and a second Shutdown is harmless. Shutdown closed the queue, so a request
// after it panicked on the closed channel, and so did a second Shutdown; a
// request queued after the context ended was never taken. No worker runs
// here (MaxConcurrentStaging 0), so no request is taken.
func TestShutdown_FailsWhatNoWorkerTook(t *testing.T) {
	for _, end := range []string{"Shutdown", "its context"} {
		t.Run(end, func(t *testing.T) {
			config := DefaultStagingConfig()
			config.MaxConcurrentStaging = 0
			sbm := NewStagingBufferManager(config)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			sbm.Start(ctx)

			var calls atomic.Int32
			got := make(chan error, 1)
			if err := sbm.StageChunk(request1742("queued", &calls, got), ChunkBoundary{Size: 19}); err != nil {
				t.Fatalf("StageChunk: %v", err)
			}

			switch end {
			case "Shutdown":
				if err := sbm.Shutdown(); err != nil {
					t.Fatalf("Shutdown: %v", err)
				}
				// Shutdown has failed the queued request by the time it
				// returns.
				select {
				case err := <-got:
					if !shutDown1742(err) {
						t.Errorf("the queued request's Callback got %v, want a shut_down StagingError", err)
					}
				default:
					t.Fatal("Shutdown returned before the queued request's Callback was called")
				}
			case "its context":
				cancel()
				select {
				case err := <-got:
					if !shutDown1742(err) {
						t.Errorf("the queued request's Callback got %v, want a shut_down StagingError", err)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("the queued request's Callback was never called after the context ended")
				}
			}

			if err := sbm.StageChunk(request1742("after", &calls, nil), ChunkBoundary{Size: 19}); !shutDown1742(err) {
				t.Errorf("StageChunk after the end = %v, want a shut_down StagingError", err)
			}
			if err := sbm.Shutdown(); err != nil {
				t.Errorf("a second Shutdown: %v", err)
			}
			if n := calls.Load(); n != 1 {
				t.Errorf("Callbacks called %d times, want 1: the queued request's", n)
			}
		})
	}
}

// TestShutdown_WhileStaging pins the same with requests staged while
// Shutdown runs, which -race checks too. Every request StageChunk accepted
// has had its Callback called once, by a worker or by Shutdown, by the time
// Shutdown and the staging have both returned; the rest were refused or
// found the queue full. StageChunk could send on the queue Shutdown had
// closed, which panicked. One worker runs: two race on the compression
// selector's prediction cache, a map they both write under its read lock,
// which is no part of this.
func TestShutdown_WhileStaging(t *testing.T) {
	const rounds, stagers, requests = 50, 4, 50
	for round := 0; round < rounds; round++ {
		config := DefaultStagingConfig()
		config.MaxConcurrentStaging = 1
		sbm := NewStagingBufferManager(config)
		sbm.Start(context.Background())

		var calls, accepted atomic.Int32
		var wg sync.WaitGroup
		start := make(chan struct{})
		for s := 0; s < stagers; s++ {
			wg.Add(1)
			go func(s int) {
				defer wg.Done()
				<-start
				for i := 0; i < requests; i++ {
					id := fmt.Sprintf("round-%d-stager-%d-%d", round, s, i)
					if err := sbm.StageChunk(request1742(id, &calls, nil), ChunkBoundary{Size: 19}); err == nil {
						accepted.Add(1)
					}
				}
			}(s)
		}
		shutdown := make(chan error, 1)
		go func() {
			<-start
			shutdown <- sbm.Shutdown()
		}()
		close(start)

		select {
		case err := <-shutdown:
			if err != nil {
				t.Fatalf("round %d: Shutdown: %v", round, err)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("round %d: Shutdown never returned", round)
		}
		wg.Wait()
		if c, a := calls.Load(), accepted.Load(); c != a {
			t.Fatalf("round %d: %d Callbacks for %d accepted requests, want one each", round, c, a)
		}
		if err := sbm.Shutdown(); err != nil {
			t.Fatalf("round %d: a second Shutdown: %v", round, err)
		}
	}
}
