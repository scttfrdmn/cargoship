package staging

import (
	"context"
	"testing"

	"go.uber.org/goleak"
)

// TestStop_EndsTheStagersGoroutines pins #1991: a PredictiveStager's Stop
// cancels the context it starts its subsystems on, but the buffer manager
// and the performance predictor ignored that context, so their goroutines
// outlived the stager. Each case starts one of them, ends it the way its
// owner does, and requires every goroutine it started to have ended.
func TestStop_EndsTheStagersGoroutines(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "stager's Stop",
			run: func(t *testing.T) {
				ps := NewPredictiveStager(context.Background(), DefaultStagingConfig())
				if err := ps.Start(); err != nil {
					t.Fatalf("Start: %v", err)
				}
				if err := ps.Stop(); err != nil {
					t.Fatalf("Stop: %v", err)
				}
			},
		},
		{
			name: "buffer manager's context",
			run: func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				NewStagingBufferManager(DefaultStagingConfig()).Start(ctx)
				cancel()
			},
		},
		{
			name: "predictor's context",
			run: func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				NewPerformancePredictor(DefaultStagingConfig()).Start(ctx)
				cancel()
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			current := goleak.IgnoreCurrent()
			tt.run(t)
			if err := goleak.Find(current); err != nil {
				t.Errorf("goroutines left running after it ended:\n%v", err)
			}
		})
	}
}

// TestShutdown_StillEndsAfterItsContextDoes pins that #1991's context hook
// doesn't break the explicit Shutdown after the context ends: Shutdown still
// returns. It found a worker that took the closed queue's nil request and
// panicked, as Shutdown cancelled and closed the queue at once. #1742:
// Shutdown no longer closes the queue, so no worker can take a nil request,
// and the check for one is gone.
func TestShutdown_StillEndsAfterItsContextDoes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	sbm := NewStagingBufferManager(DefaultStagingConfig())
	pp := NewPerformancePredictor(DefaultStagingConfig())
	sbm.Start(ctx)
	pp.Start(ctx)
	cancel()
	if err := sbm.Shutdown(); err != nil {
		t.Errorf("buffer manager Shutdown: %v", err)
	}
	if err := pp.Shutdown(); err != nil {
		t.Errorf("predictor Shutdown: %v", err)
	}
}
