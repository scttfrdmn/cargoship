package s3

import (
	"context"
	"sync"
	"testing"
	"time"
)

// TestBBRProber_SamplesAndStateMachineDoNotRace pins #1299. The upload path
// feeds samples (OnPacketAcknowledged, OnPacketLost) from the part readers
// while runBBRLoop advances the state machine. The two sides took different
// mutexes (sampleMu vs mu) over the same fields, so shouldExitStartup read
// bandwidthSamples while recordBandwidthSample appended to it, and
// calculateBDP read minRTT while updateRTTEstimate wrote it. GetMetrics also
// returned the live StateTransitions map, which transitionToState keeps
// incrementing.
//
// The goroutines share no synchronisation except the prober's own locks, so
// under -race this fails deterministically when those locks don't cover the
// state, however the scheduler interleaves them.
func TestBBRProber_SamplesAndStateMachineDoNotRace(t *testing.T) {
	tests := []struct {
		name string
		// startupThreshold 0 holds the prober in STARTUP, so every tick runs
		// shouldExitStartup over bandwidthSamples (the pair #1299 reported).
		startupThreshold float64
		// losses feeds OnPacketLost; with LossThreshold 0 each one runs
		// handleLossEvent's state transition from the sampling side.
		losses bool
	}{
		{name: "startup", startupThreshold: 0},
		{name: "loss transitions", startupThreshold: NewDefaultBBRConfig().StartupThreshold, losses: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := NewDefaultBBRConfig()
			cfg.StartupThreshold = tt.startupThreshold
			cfg.LossThreshold = 0
			bbr := NewBBRBandwidthProber(context.Background(), cfg)
			if err := bbr.StartProbing(); err != nil {
				t.Fatalf("StartProbing: %v", err)
			}
			t.Cleanup(func() { _ = bbr.StopProbing() })

			const n = 200
			start := make(chan struct{})
			var wg sync.WaitGroup
			run := func(fn func(i int)) {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					for i := range n {
						fn(i)
					}
				}()
			}

			base := time.Now()
			// The part readers: each Read becomes a sent+acked sample.
			run(func(i int) {
				sent := base.Add(time.Duration(i) * time.Millisecond)
				rtt := time.Duration(1+i%7) * time.Millisecond
				bbr.OnPacketSent(64<<10, sent)
				bbr.OnPacketAcknowledged(64<<10, sent, sent.Add(rtt), rtt)
			})
			// The BBR loop's tick, driven directly so the test needs no 100 ms ticker.
			run(func(int) { bbr.updateBBRState() })
			// S3 SlowDown signals and readers of the prober's state.
			run(func(int) {
				if tt.losses {
					bbr.OnPacketLost(1, time.Now())
				}
				m := bbr.GetMetrics()
				_ = m.StateTransitions[BBRStateDrain]
				_ = bbr.GetPacingRate() + bbr.GetCurrentBandwidth()
				_ = bbr.GetCurrentRTT() + time.Duration(bbr.GetCongestionWindow())
			})

			close(start)
			wg.Wait()

			want := int64(0)
			if tt.losses {
				want = n
			}
			if got := bbr.GetMetrics().TotalLossEvents; got != want {
				t.Fatalf("TotalLossEvents = %d, want %d", got, want)
			}
		})
	}
}

// TestBBRProber_GetMetricsReturnsACopy: the snapshot's maps must not alias the
// prober's, or a caller reading them races the next state transition (#1299).
func TestBBRProber_GetMetricsReturnsACopy(t *testing.T) {
	bbr := NewBBRBandwidthProber(context.Background(), nil)
	bbr.mu.Lock()
	bbr.transitionToState(BBRStateDrain)
	bbr.mu.Unlock()

	snap := bbr.GetMetrics()
	if got := snap.StateTransitions[BBRStateDrain]; got != 1 {
		t.Fatalf("snapshot StateTransitions[drain] = %d, want 1", got)
	}
	snap.StateTransitions[BBRStateDrain] = 99
	snap.ModeTransitions[BBRProbingModeDrain] = 99

	again := bbr.GetMetrics()
	if got := again.StateTransitions[BBRStateDrain]; got != 1 {
		t.Fatalf("writing the snapshot changed the prober: StateTransitions[drain] = %d, want 1", got)
	}
	if got := again.ModeTransitions[BBRProbingModeDrain]; got != 0 {
		t.Fatalf("writing the snapshot changed the prober: ModeTransitions[drain] = %d, want 0", got)
	}
}

// TestBBRProber_LoopTicksWhileActive: runBBRLoop now reads isActive through
// active(), under mu (#1299). It must still advance the state machine while
// probing is on, and active() must follow StartProbing and StopProbing.
func TestBBRProber_LoopTicksWhileActive(t *testing.T) {
	bbr := NewBBRBandwidthProber(context.Background(), nil)
	if bbr.active() {
		t.Fatal("active before StartProbing")
	}
	if err := bbr.StartProbing(); err != nil {
		t.Fatalf("StartProbing: %v", err)
	}
	if !bbr.active() {
		t.Fatal("not active after StartProbing")
	}
	// The loop ticks every 100 ms; each tick counts a probe.
	deadline := time.Now().Add(5 * time.Second)
	for bbr.GetMetrics().TotalProbes == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the BBR loop never advanced the state machine")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := bbr.StopProbing(); err != nil {
		t.Fatalf("StopProbing: %v", err)
	}
	if bbr.active() {
		t.Fatal("still active after StopProbing")
	}
}
