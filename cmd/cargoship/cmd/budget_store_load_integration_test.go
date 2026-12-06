//go:build integration

package cmd

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestBudgetStore_S3LoadsWhileOthersRecord runs the S3 budget store's Load
// against the emulator while other processes record spend in it (#1609, the
// review's second round, points 2 and 3). A Load took every object changed
// since its listing for a budget move, and compared the listing's ETags with
// GetObject's as raw strings, so an S3-compatible store that quotes them
// differently failed every Load. Under steady writes no read fails, and every
// recorded upload is in the store at the end.
func TestBudgetStore_S3LoadsWhileOthersRecord(t *testing.T) {
	e := newUploadEmulator(t)
	// Price from the fallback table: the Pricing API endpoint refuses.
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1")
	store := fmt.Sprintf("s3://%s/budgets-1609-%d", e.bucket, time.Now().UnixNano())
	budgetStoreHome(t, store)
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)
	runBudgetStore(t, "set", "p1609a", "--cost", "1000", "--store", store)
	runBudgetStore(t, "set", "p1609b", "--cost", "1000", "--store", store)

	ctx := context.Background()
	awsCfg, err := loadAWSConfig(ctx, "", "")
	require.NoError(t, err)
	cc := costConfig().CostControl
	open := func() (*cost.Manager, error) {
		c := cc
		return cost.NewManagerWithStoreSpec(ctx, &c, awsCfg, nil, store)
	}

	// Two writers record to budgeted projects (their own objects), one to a
	// project without a budget (global.json). The writers don't touch t: their
	// errors, and the reads', are checked once every writer is done, so a
	// failed read can't end the test while writers still run (the review's
	// round 6).
	projects := []string{"p1609a", "p1609b", "p1609-unbudgeted"}
	const uploads = 4
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		writeErrs []error
	)
	for _, project := range projects {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fail := func(err error) {
				mu.Lock()
				defer mu.Unlock()
				writeErrs = append(writeErrs, fmt.Errorf("%s: %w", project, err))
			}
			m, err := open()
			if err != nil {
				fail(err)
				return
			}
			for i := range uploads {
				if err := m.RecordCompletedUpload(ctx, fmt.Sprintf("f%d", i), 1<<20, 1,
					cargoconfig.StorageClassStandard, testRegion, fmt.Sprintf("%s-%d", project, i), project, nil); err != nil {
					fail(err)
				}
			}
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()

	reads := 0
	var readErrs []error
	for running := true; running; reads++ {
		select {
		case <-done:
			running = false
		default:
		}
		if _, err := open(); err != nil {
			readErrs = append(readErrs, fmt.Errorf("read %d of the store while others record: %w", reads, err))
		}
	}
	wg.Wait()
	assert.Empty(t, writeErrs, "every upload is recorded")
	require.Empty(t, readErrs, "no read fails")

	m, err := open()
	require.NoError(t, err)
	assert.Len(t, m.GetReporter().SnapshotRecords(), len(projects)*uploads, "every upload's cost is in the store")
	t.Logf("%d reads while %d writers recorded %d uploads each", reads, len(projects), uploads)
}
