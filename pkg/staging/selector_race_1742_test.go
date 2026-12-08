package staging

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestSelectCompressionAlgorithm_Concurrently pins a #1742 follow-up to
// #1991: the selector chooses under its read lock, so selections run at
// once, but its learning engine wrote and read its prediction cache, a
// plain map, under that shared lock. Two selections at once were a data
// race, and concurrent map writes are fatal. Run it with -race.
func TestSelectCompressionAlgorithm_Concurrently(t *testing.T) {
	const selectors, selections = 8, 100
	acs := NewAdaptiveCompressionSelector(DefaultAdaptiveCompressionConfig())
	var wg sync.WaitGroup
	for s := 0; s < selectors; s++ {
		wg.Add(1)
		go func(s int) {
			defer wg.Done()
			for i := 0; i < selections; i++ {
				// Different keys, so the cache is written as well as read.
				decision, err := acs.SelectCompressionAlgorithm(
					&ContentProfile{ContentType: "text", Size: 1 << 10, Entropy: 3.5},
					&NetworkCondition{BandwidthMBps: float64(10 + i%5), LatencyMs: 50, Reliability: 0.95},
					&CompressionContext{FileName: fmt.Sprintf("selector-%d-%d", s, i), FileSize: 1 << 10, Priority: s},
				)
				if err != nil {
					t.Errorf("SelectCompressionAlgorithm: %v", err)
					return
				}
				if decision.SelectedAlgorithm == "" {
					t.Errorf("SelectCompressionAlgorithm chose no algorithm")
					return
				}
			}
		}(s)
	}
	wg.Wait()
}

// TestStagingWorkers_StageConcurrently pins the same through the buffer
// manager's workers: each one chooses the compression of the chunk it
// stages, so more than one worker raced on the selector's cache. Every
// request is staged, by several workers at once. Run it with -race.
func TestStagingWorkers_StageConcurrently(t *testing.T) {
	const requests = 200
	config := DefaultStagingConfig()
	config.MaxConcurrentStaging = 4
	config.StagingQueueDepth = requests
	sbm := NewStagingBufferManager(config)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sbm.Start(ctx)

	var staged sync.WaitGroup
	var mu sync.Mutex
	var failures []string
	for i := 0; i < requests; i++ {
		staged.Add(1)
		req := &StagingRequest{
			StreamID:     fmt.Sprintf("worker-race-%d", i),
			Reader:       strings.NewReader("cargoship-test 1742 worker race"),
			ExpectedSize: 31,
			ContentType:  "text",
			Priority:     i % 7,
			Callback: func(_ *StagedChunk, err error) {
				defer staged.Done()
				if err != nil {
					mu.Lock()
					failures = append(failures, err.Error())
					mu.Unlock()
				}
			},
		}
		if err := sbm.StageChunk(req, ChunkBoundary{Size: 31}); err != nil {
			t.Fatalf("StageChunk %d: %v", i, err)
		}
	}

	done := make(chan struct{})
	go func() {
		staged.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the workers never staged every request")
	}
	if len(failures) > 0 {
		t.Errorf("%d requests failed to stage, first: %s", len(failures), failures[0])
	}
	if err := sbm.Shutdown(); err != nil {
		t.Errorf("Shutdown: %v", err)
	}
}
