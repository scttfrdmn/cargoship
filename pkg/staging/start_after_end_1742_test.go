package staging

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"
)

// TestStart_AfterTheEndStartsNothing pins #1742's review of #2006: Start
// after the buffer manager has ended starts no goroutine, so nothing takes
// a request from the queue the end has drained. A Start then that started
// its workers, on the context the end cancelled, could take a request
// before seeing that, and a Start while Shutdown waited for the goroutines
// could add to the wait group the wait was on.
func TestStart_AfterTheEndStartsNothing(t *testing.T) {
	t.Run("after Shutdown", func(t *testing.T) {
		current := goleak.IgnoreCurrent()
		config := DefaultStagingConfig()
		config.MaxConcurrentStaging = 64
		sbm := NewStagingBufferManager(config)
		sbm.Start(context.Background())
		if err := sbm.Shutdown(); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		// StageChunk refuses a request now, so this one goes on the queue
		// directly, before Start, as one a worker started now could take: a
		// worker given both it and the end of its context takes either.
		var calls atomic.Int32
		sbm.stagingQueue <- request1742("after the end", &calls, nil)
		sbm.Start(context.Background())

		if err := goleak.Find(current); err != nil {
			t.Errorf("Start after Shutdown left goroutines running:\n%v", err)
		}
		if n := calls.Load(); n != 0 {
			t.Errorf("a request queued after the end had its Callback called %d times, want none: no worker runs", n)
		}
		if n := len(sbm.stagingQueue); n != 1 {
			t.Errorf("queue length = %d, want 1: nothing took the request", n)
		}
	})

	// -race checks this one: Start and Shutdown at once, many times over.
	t.Run("while Shutdown runs", func(t *testing.T) {
		current := goleak.IgnoreCurrent()
		for round := 0; round < 200; round++ {
			sbm := NewStagingBufferManager(DefaultStagingConfig())
			var wg sync.WaitGroup
			start := make(chan struct{})
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				sbm.Start(context.Background())
			}()
			go func() {
				defer wg.Done()
				<-start
				if err := sbm.Shutdown(); err != nil {
					t.Errorf("round %d: Shutdown: %v", round, err)
				}
			}()
			close(start)
			wg.Wait()
			// Started first or not at all, the manager has ended.
			if err := sbm.Shutdown(); err != nil {
				t.Fatalf("round %d: a second Shutdown: %v", round, err)
			}
		}
		if err := goleak.Find(current); err != nil {
			t.Errorf("goroutines left running:\n%v", err)
		}
	})
}

// TestShutdown_WaitsForAWorkersCallback pins #1742's review of #2006: when
// Shutdown returns, a worker that had taken a request has finished with it,
// its Callback included. Shutdown's wait for the goroutines is what makes it
// so; this holds a worker in the Callback and checks that Shutdown doesn't
// return until the Callback has.
func TestShutdown_WaitsForAWorkersCallback(t *testing.T) {
	config := DefaultStagingConfig()
	config.MaxConcurrentStaging = 1
	sbm := NewStagingBufferManager(config)
	sbm.Start(context.Background())

	entered, release := make(chan struct{}), make(chan struct{})
	var returned atomic.Bool
	req := &StagingRequest{
		StreamID:     "held",
		Reader:       strings.NewReader("cargoship-test 1742"),
		ExpectedSize: 19,
		ContentType:  "text",
		Callback: func(_ *StagedChunk, _ error) {
			close(entered)
			<-release
			returned.Store(true)
		},
	}
	if err := sbm.StageChunk(req, ChunkBoundary{Size: 19}); err != nil {
		t.Fatalf("StageChunk: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("no worker called the request's Callback")
	}

	done := make(chan error, 1)
	go func() { done <- sbm.Shutdown() }()
	select {
	case err := <-done:
		close(release)
		t.Fatalf("Shutdown returned (%v) while a worker was in a request's Callback", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Shutdown never returned once the Callback had")
	}
	if !returned.Load() {
		t.Error("Shutdown returned before the worker's Callback did")
	}
}
