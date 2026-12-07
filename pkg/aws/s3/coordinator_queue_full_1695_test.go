package s3

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestScheduleUpload_QueueFullReleasesTheSlot pins #1695: ScheduleUpload
// allocated an in-flight slot, then found the prefix's queue full and
// returned prefix_queue_full without giving the slot back. Each refusal
// leaked one, so once refusals filled the congestion window, every schedule
// failed with congestion_window_full, even after the queue drained.
func TestScheduleUpload_QueueFullReleasesTheSlot(t *testing.T) {
	config := DefaultCoordinationConfig()
	config.PipelineDepth = 2
	gcc := NewGlobalCongestionController(config)
	pc := NewPipelineCoordinator(context.Background(), config, gcc)
	require.NoError(t, pc.Start())
	t.Cleanup(func() { _ = pc.Stop() })
	require.NoError(t, pc.RegisterPrefix("p", 100))

	// Fill the queue directly, so nothing is allocated for what is in it.
	queue := pc.prefixChannels["p"]
	for range cap(queue) {
		queue <- &ScheduledUpload{PrefixID: "p"}
	}

	// One refusal more than the window holds: each leaked slot used to stay.
	for i := range config.GlobalCongestionWindow + 1 {
		err := pc.ScheduleUpload(&ScheduledUpload{ArchivePath: fmt.Sprintf("refused-%d", i)})
		var ce *CoordinationError
		require.ErrorAs(t, err, &ce)
		require.Equal(t, "prefix_queue_full", ce.Type, "refusal %d", i+1)
		require.Zero(t, gcc.GetMetrics().TotalInFlight, "refusal %d left its in-flight slot allocated", i+1)
	}

	for range cap(queue) {
		<-queue
	}
	require.NoError(t, pc.ScheduleUpload(&ScheduledUpload{ArchivePath: "after"}), "a drained queue must take an upload")
	assert.Equal(t, 1, gcc.GetMetrics().TotalInFlight)
}

// TestReleaseResources_UndoesTheAllocation pins what #1695's release gives
// back: the in-flight slot, and the priority multiplier AllocateResources
// applied to the prefix's bandwidth. A release with nothing in flight, or of
// a prefix that isn't registered, changes nothing.
func TestReleaseResources_UndoesTheAllocation(t *testing.T) {
	gcc := NewGlobalCongestionController(DefaultCoordinationConfig())
	gcc.RegisterPrefix("p", 100)
	upload := &ScheduledUpload{PrefixID: "p", Priority: 1} // a 0.5 multiplier

	_, err := gcc.AllocateResources(upload)
	require.NoError(t, err)
	a := gcc.prefixAllocation["p"]
	require.Equal(t, 1, a.InFlight)
	require.Equal(t, 50.0, a.AllocatedBandwidthMBps)

	gcc.ReleaseResources(upload)
	assert.Zero(t, a.InFlight)
	assert.Equal(t, 100.0, a.AllocatedBandwidthMBps)

	gcc.ReleaseResources(upload)
	assert.Zero(t, a.InFlight, "a release with nothing in flight changes nothing")
	assert.Equal(t, 100.0, a.AllocatedBandwidthMBps)

	gcc.ReleaseResources(&ScheduledUpload{PrefixID: "unregistered"})
}
