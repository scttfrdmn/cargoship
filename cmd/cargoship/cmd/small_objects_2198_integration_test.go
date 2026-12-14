//go:build integration

package cmd

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// mixedSizesTree writes 40 files of 4 KB and 4 of 1 MiB: few and small
// enough that an upload stores them directly, one object each, and averaging
// under 128 KB. It returns the tree and its files' sizes.
func mixedSizesTree(t *testing.T) (string, []int64) {
	t.Helper()
	files := map[string]string{}
	var sizes []int64
	add := func(name string, size int) {
		files[name] = strings.Repeat("x", size)
		sizes = append(sizes, int64(size))
	}
	for i := range 40 {
		add(fmt.Sprintf("small/f%02d.txt", i), 4*1024)
	}
	for i := range 4 {
		add(fmt.Sprintf("large/f%02d.bin", i), 1<<20)
	}
	return writeSourceTree(t, files), sizes
}

// projectEntries is the accrual ledger's entries of project.
func projectEntries(t *testing.T, project string) []cost.AccrualEntry {
	t.Helper()
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	var out []cost.AccrualEntry
	for _, e := range mgr.AccrualLedger().Entries {
		if e.Project == project {
			out = append(out, e)
		}
	}
	return out
}

// directObjects is how many of the objects under prefix are direct files.
func (e *uploadEmulator) directObjects(t *testing.T, prefix string) int {
	t.Helper()
	var n int
	for _, k := range e.keys(t, prefix) {
		if strings.Contains(k, "/files/") {
			n++
		}
	}
	return n
}

// TestDirectUpload_RecordsEachObjectAtTheClassMinimum pins #2198 against the
// emulator: a direct upload of 40 files of 4 KB and 4 of 1 MiB to
// STANDARD_IA. S3 bills each object there at no less than 128 KB, but the
// record applied the minimum to the objects' average, 97 KB, so it billed
// 44 × 128 KB, 5.5 MiB, where S3 bills 40 × 128 KB and 4 × 1 MiB, 9 MiB. The
// upload's accrual entry now records its objects under 128 KB, and a month
// of it costs what S3 bills each object.
func TestDirectUpload_RecordsEachObjectAtTheClassMinimum(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1") // the fallback table's prices
	const project = "small-objects-2198"
	src, sizes := mixedSizesTree(t)
	prefix := fmt.Sprintf("small-objects-2198-%d", time.Now().UnixNano())
	require.NoError(t, uploadWithBudget(t, e, src, prefix, "--project", project))
	require.Equal(t, len(sizes), e.directObjects(t, prefix), "the upload must store each file as its own object (direct mode)")

	entries := projectEntries(t, project)
	require.Len(t, entries, 1, "one class, one entry")
	en := entries[0]
	if assert.NotNil(t, en.Small, "the record counts the objects under 128 KB") {
		assert.Equal(t, pricingfallback.SmallObjectsOf(sizes...), *en.Small)
	}

	// A calendar month of it, the one after the record's, as S3 bills each
	// object: at no less than 128 KB.
	var billed int64
	for _, s := range sizes {
		billed += max(s, pricingfallback.SmallObjectBytes)
	}
	start := en.Start.UTC()
	from := time.Date(start.Year(), start.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	got := en.Cost(from, from.AddDate(0, 1, 0)).Storage
	gb := float64(billed) / (1 << 30)
	assert.InDelta(t, gb*en.Rate.List, got.ListCost, 1e-12, "a month of %d objects, each billed at least 128 KB", len(sizes))
	assert.InDelta(t, gb*en.Rate.Net, got.NetCost, 1e-12)
}

// TestDirectUpload_TheGateBillsEachObjectAtTheClassMinimum pins #2198 for
// the pre-write gate: it priced the direct upload of mixedSizesTree to
// STANDARD_IA on its objects' average size, so a cost budget between that
// and what S3 bills each object let it through. It prices each object at no
// less than 128 KB now, and refuses before anything is stored.
func TestDirectUpload_TheGateBillsEachObjectAtTheClassMinimum(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1") // the fallback table's prices
	const project = "small-objects-2198-gate"
	src, sizes := mixedSizesTree(t)
	n := int64(len(sizes))
	small := pricingfallback.SmallObjectsOf(sizes...)

	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	p := cost.Projection{Window: cost.Window{Type: cost.WindowLifetime}, At: time.Now()}
	class := cargoconfig.StorageClassStandardIA
	averaged := gatedCost(t, mgr, class, p, project, budgetLoad{sizeGB: treeGB(t, src), objects: n})
	each := gatedCost(t, mgr, class, p, project, budgetLoad{sizeGB: treeGB(t, src), objects: n, small: &small})
	require.Greater(t, each, averaged, "S3 bills each object at no less than 128 KB")
	runBudgetCmd(t, "set", project, "--period", "lifetime", "--cost", strconv.FormatFloat((averaged+each)/2, 'g', -1, 64))

	prefix := fmt.Sprintf("small-objects-2198-gate-%d", time.Now().UnixNano())
	err = uploadWithBudget(t, e, src, prefix, "--project", project)
	var over *cost.BudgetExceededError
	require.True(t, errors.As(err, &over), "the gate must refuse what S3 bills each object over the budget, got %v", err)
	assert.Empty(t, e.keys(t, prefix), "nothing may be written over the budget")
}
