package multiregion

import (
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/charmbracelet/log"
	"github.com/stretchr/testify/require"
)

// newRaceTestCoordinator returns an initialized coordinator with no
// background services running, so every concurrent access in the race tests
// below comes from a goroutine the test starts itself.
//
// The logger discards: charmbracelet/log takes a mutex on every emitted line,
// and a lock the reader and writer both pass through would give the race
// detector a happens-before edge that hides the unsynchronised access (the
// reason #708 only ever surfaced intermittently on CI). A discarding logger
// returns before that mutex, so each pair below is either ordered by the
// region-state lock or reported, independent of scheduling.
func newRaceTestCoordinator(t *testing.T, strategy LoadBalancingStrategy) *DefaultCoordinator {
	t.Helper()

	region := func(name string, priority int) Region {
		return Region{
			Name:      name,
			AWSConfig: aws.Config{Region: name},
			Status:    RegionStatusHealthy,
			Priority:  priority,
			Weight:    50,
			Capacity:  RegionCapacity{MaxConcurrentUploads: 10, MaxBandwidthMbps: 1000},
			HealthCheck: HealthCheckConfig{
				Enabled:          true,
				Interval:         time.Hour,
				Timeout:          5 * time.Second,
				FailureThreshold: 1,
				SuccessThreshold: 1,
			},
		}
	}
	config := &MultiRegionConfig{
		Enabled:       true,
		PrimaryRegion: "us-east-1",
		Regions:       []Region{region("us-east-1", 1), region("us-west-2", 2)},
		LoadBalancing: LoadBalancingConfig{Strategy: strategy},
		// AutoFailover is on so shouldTriggerFailover evaluates region state;
		// the hour-long interval keeps the detection loop from ever firing.
		Failover: FailoverConfig{
			AutoFailover:      true,
			Strategy:          FailoverGraceful,
			DetectionInterval: time.Hour,
			FailoverTimeout:   time.Second,
		},
		Monitoring: MonitoringConfig{Enabled: false},
	}

	c := NewCoordinator()
	c.logger = log.New(io.Discard)
	require.NoError(t, c.Initialize(context.Background(), config))
	t.Cleanup(func() { _ = c.Shutdown(context.Background()) })
	return c
}

// runConcurrently starts every fn at once and waits for all of them. The only
// synchronisation between them is the start gate, so any happens-before edge
// between their memory accesses must come from the code under test.
func runConcurrently(fns ...func()) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, fn := range fns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			fn()
		}()
	}
	close(start)
	wg.Wait()
}

// TestRegionStateConcurrentAccess pairs each path that writes shared region
// state with a path that reads it from another goroutine (#708). The load
// balancer, the region selector and the coordinator all alias the same
// config.Regions values, so the pair must be ordered by one lock. Under -race
// an unordered pair fails the subtest; before the fix every subtest here did.
//
// Each pair is deterministic: on the unfixed code one side either takes no
// lock at all or takes only read locks (which give the race detector no
// edge between readers), so no interleaving orders the two accesses.
func TestRegionStateConcurrentAccess(t *testing.T) {
	ctx := context.Background()
	upload := func(c *DefaultCoordinator, id string) func() {
		return func() {
			_, _ = c.Upload(ctx, &UploadRequest{ID: id, Size: 1024})
		}
	}

	tests := []struct {
		name     string
		strategy LoadBalancingStrategy
		fns      func(c *DefaultCoordinator) []func()
	}{
		{
			// load_balancer.go GetAvailableRegions read Status with no lock
			// while the health check wrote it under the coordinator's mu.
			name: "load balancer reads status during a health check",
			fns: func(c *DefaultCoordinator) []func() {
				live := c.regions["us-east-1"]
				return []func(){
					func() { c.performRegionHealthCheck(live) },
					func() { _, _ = c.loadBalancer.GetAvailableRegions(ctx) },
				}
			},
		},
		{
			// The balancer's UpdateRegionStatus wrote the shared Region with
			// no lock; Upload read it in GetAvailableRegions and
			// executeUploadInRegion.
			name: "upload during a load balancer status update",
			fns: func(c *DefaultCoordinator) []func() {
				return []func(){
					upload(c, "race-upload-status"),
					func() { _ = c.loadBalancer.UpdateRegionStatus(ctx, "us-east-1", RegionStatusDegraded) },
				}
			},
		},
		{
			name: "coordinator status read during a load balancer status update",
			fns: func(c *DefaultCoordinator) []func() {
				return []func(){
					func() { _, _ = c.GetRegionStatus(ctx) },
					func() { _ = c.loadBalancer.UpdateRegionStatus(ctx, "us-west-2", RegionStatusDegraded) },
				}
			},
		},
		{
			// getAlternativeRegions handed out live *Region pointers that
			// executeUploadInRegion then read after the lock was released.
			name: "failover upload reads an alternative region during a status update",
			fns: func(c *DefaultCoordinator) []func() {
				return []func(){
					func() {
						for _, r := range c.getAlternativeRegions("us-east-1") {
							_, _ = c.executeUploadInRegion(ctx, &UploadRequest{ID: "race-alt", Size: 1024}, r)
						}
					},
					func() { _ = c.loadBalancer.UpdateRegionStatus(ctx, "us-west-2", RegionStatusHealthy) },
				}
			},
		},
		{
			// collectRegionMetrics wrote Capacity.CurrentUtilization with no
			// lock; selectFailoverTarget read it under RLock.
			name: "failover target selection during metrics collection",
			fns: func(c *DefaultCoordinator) []func() {
				return []func(){
					c.collectMetrics,
					func() { _ = c.selectFailoverTarget("us-east-1") },
				}
			},
		},
		{
			// collectRegionMetrics wrote Metrics.ThroughputMbps with no lock;
			// calculateUploadDuration read it under RLock.
			name: "upload duration during metrics collection",
			fns: func(c *DefaultCoordinator) []func() {
				live := c.regions["us-west-2"]
				return []func(){
					c.collectMetrics,
					func() { _ = c.calculateUploadDuration(&UploadRequest{Size: 1024}, live) },
				}
			},
		},
		{
			// shouldTriggerFailover read ErrorRate and CurrentUtilization under
			// RLock while collectRegionMetrics wrote them with no lock.
			name: "failure detection during metrics collection",
			fns: func(c *DefaultCoordinator) []func() {
				return []func(){
					c.collectMetrics,
					c.detectAndHandleFailures,
				}
			},
		},
		{
			// routeAdaptive wrote each region's performance score while
			// holding only performanceMutex.RLock, so two uploads collided.
			name:     "concurrent adaptive uploads",
			strategy: LoadBalancingAdaptive,
			fns: func(c *DefaultCoordinator) []func() {
				return []func(){upload(c, "race-adaptive-a"), upload(c, "race-adaptive-b")}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			strategy := tt.strategy
			if strategy == "" {
				strategy = LoadBalancingRoundRobin
			}
			c := newRaceTestCoordinator(t, strategy)
			runConcurrently(tt.fns(c)...)
		})
	}
}

// TestLoadBalancerReturnsRegionCopies pins the ownership rule that makes the
// fix hold: a region handed out by the balancer is the caller's copy, so a
// caller that reads it after the lock is released (Upload, failover) cannot
// race the health check or the metrics collector (#708).
func TestLoadBalancerReturnsRegionCopies(t *testing.T) {
	ctx := context.Background()
	c := newRaceTestCoordinator(t, LoadBalancingRoundRobin)

	regions, err := c.loadBalancer.GetAvailableRegions(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, regions)
	for _, r := range regions {
		require.NotSame(t, c.regions[r.Name], r, "GetAvailableRegions returned the live region %s", r.Name)
	}

	routed, err := c.loadBalancer.Route(ctx, &UploadRequest{ID: "copy-check"})
	require.NoError(t, err)
	require.NotSame(t, c.regions[routed.Name], routed, "Route returned the live region %s", routed.Name)

	for _, r := range c.getAlternativeRegions("us-east-1") {
		require.NotSame(t, c.regions[r.Name], r, "getAlternativeRegions returned the live region %s", r.Name)
	}

	// A status written through the balancer is visible to the coordinator,
	// because both still describe the same underlying region.
	require.NoError(t, c.loadBalancer.UpdateRegionStatus(ctx, "us-west-2", RegionStatusDegraded))
	status, err := c.GetRegionStatus(ctx)
	require.NoError(t, err)
	require.Equal(t, RegionStatusDegraded, status["us-west-2"])
}
