package cost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// #1391 PR 3: contract pricing in the recorded ledger. Each record keeps its
// list cost, its net cost and the names of the discounts applied; budgets are
// enforced on net; trims and merges keep both totals.

// contractCostConfig is testCostConfig with a 10% EDP and a 50% DEEP_ARCHIVE
// storage PPA.
func contractCostConfig() *config.CostControlConfig {
	c := testCostConfig()
	c.Pricing.Discounts = []config.Discount{
		{Name: "EDP", Percent: 10},
		{Name: "PPA archive", Percent: 50, StorageClasses: []config.StorageClass{config.StorageClassDeepArchive}, Components: []string{config.PriceComponentStorage}},
	}
	return c
}

// TestRecordCompletedUpload_RecordsListNetAndNames: the record's Cost is the
// net cost, OriginalCost the list cost, DiscountApplied the savings, and
// Discounts names what applied.
func TestRecordCompletedUpload_RecordsListNetAndNames(t *testing.T) {
	isolateBudgetStore(t)
	m, err := NewManager(contractCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	ctx := context.Background()

	est, err := m.EstimateOperationCost(ctx, "upload", 1024, 0, config.StorageClassDeepArchive, "us-east-1")
	require.NoError(t, err)
	require.NoError(t, m.RecordCompletedUpload(ctx, "up", 1024*gib, 0, config.StorageClassDeepArchive, "us-east-1", "job", "p", nil))

	stored, _, err := localStore{}.Load()
	require.NoError(t, err)
	require.Len(t, stored.Records, 1)
	r := stored.Records[0]
	assert.InDelta(t, est.TotalCost, r.Cost, 1e-12, "Cost is net")
	assert.InDelta(t, est.TotalCostListNet.ListCost, r.OriginalCost, 1e-12, "OriginalCost is list")
	assert.InDelta(t, r.OriginalCost-r.Cost, r.DiscountApplied, 1e-12, "DiscountApplied is the savings")
	assert.Equal(t, []string{"EDP", "PPA archive"}, r.Discounts)
	// #1528: the archive overhead's 8 KB an object is STANDARD storage, which
	// the DEEP_ARCHIVE PPA doesn't reach.
	objects := AssumedObjects(1024)
	billed := pricingfallback.BilledStorageGB(config.StorageClassDeepArchive, int(objects), 1024, 1024*1024*1024/float64(objects))
	deep := billed.ClassGB * pricingfallback.StoragePrice(config.StorageClassDeepArchive)
	standard := billed.StandardGB * pricingfallback.StoragePrice(config.StorageClassStandard)
	assert.InDelta(t, deep+standard, est.StorageCostListNet.ListCost, 1e-12)
	assert.InDelta(t, deep*0.9*0.5+standard*0.9+est.RequestCostListNet.ListCost*0.9, r.Cost, 1e-12,
		"DEEP_ARCHIVE storage takes both discounts; its STANDARD overhead and the requests only the EDP")
	assert.Equal(t, r.Amount(), m.GetReporter().GetProjectAmount("p"))
}

// TestCostRecord_OldRecordsReadListAsNet: a record written before contract
// pricing has no savings, so it reads as list = net = Cost, whatever its
// original_cost (very old records left it 0).
func TestCostRecord_OldRecordsReadListAsNet(t *testing.T) {
	for _, doc := range []string{
		`{"cost": 5, "original_cost": 5, "discount_applied": 0}`,
		`{"cost": 5, "original_cost": 0, "discount_applied": 0}`,
		`{"cost": 5}`,
	} {
		var r CostRecord
		require.NoError(t, json.Unmarshal([]byte(doc), &r))
		assert.Equal(t, pricelist.NewAmount(5, 5), r.Amount(), doc)
		assert.Nil(t, r.Discounts, doc)
	}
	var c CarriedTotals
	require.NoError(t, json.Unmarshal([]byte(`{"records": 3, "cost": 7, "size_gb": 1}`), &c))
	assert.Equal(t, pricelist.NewAmount(7, 7), c.Amount())
}

// TestBudget_EnforcedOnNet: a budget between the net and list cost of an
// upload lets it through with the contract pricing, and refuses it without.
func TestBudget_EnforcedOnNet(t *testing.T) {
	ctx := context.Background()
	for _, tt := range []struct {
		name    string
		cfg     *config.CostControlConfig
		refused bool
	}{
		{"with the EDP, net fits", contractCostConfig(), false},
		{"list prices, over", testCostConfig(), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			isolateBudgetStore(t)
			m, err := NewManager(tt.cfg, aws.Config{}, nil)
			require.NoError(t, err)
			est, err := m.EstimateOperationCost(ctx, "upload", 1024, 0, config.StorageClassStandard, "us-east-1")
			require.NoError(t, err)
			// 1 TB STANDARD at list is about $23.60; with 10% off, $21.24.
			require.NoError(t, m.SetProjectBudget("p", 22.5, 0, 0.8, 0.75))
			err = m.RecordOperationCost(ctx, "upload", "f", 1024*gib, 0, config.StorageClassStandard, "us-east-1", "j", "p", nil)
			var exceeded *BudgetExceededError
			assert.Equal(t, tt.refused, errors.As(err, &exceeded), "%v (estimate list %.2f, net %.2f)", err, est.TotalCostListNet.ListCost, est.TotalCost)

			st, err := m.GetProjectBudgetStatus("p")
			require.NoError(t, err)
			assert.Equal(t, st.CurrentSpend, st.CurrentSpendListNet.NetCost, "budget status reports the net it enforces")
		})
	}
}

// TestBudgetStatus_ListNet: project, global and legacy budget status report the
// spend at list and net, the net being the CurrentSpend they enforce.
func TestBudgetStatus_ListNet(t *testing.T) {
	isolateBudgetStore(t)
	cfg := testCostConfig()
	cfg.MaxMonthlyBudget = 1000
	m, err := NewManager(cfg, aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, m.SetProjectBudget("p", 100, 0, 0.8, 0.75))
	require.NoError(t, m.SetGlobalBudget(1000, 0, 0.8, 0.75))
	now := time.Now()
	m.GetReporter().RecordCost(CostRecord{JobID: "a", ProjectID: "p", Cost: 8, OriginalCost: 10, DiscountApplied: 2, Discounts: []string{"EDP"}, Timestamp: now})
	m.GetReporter().RecordCost(CostRecord{JobID: "b", ProjectID: "q", Cost: 5, OriginalCost: 5, Timestamp: now})

	st, err := m.GetProjectBudgetStatus("p")
	require.NoError(t, err)
	assert.Equal(t, 8.0, st.CurrentSpend)
	assert.Equal(t, pricelist.NewAmount(10, 8), st.CurrentSpendListNet)

	g := m.GetGlobalTeamBudgetStatus()
	assert.Equal(t, 13.0, g.CurrentSpend)
	assert.Equal(t, pricelist.NewAmount(15, 13), g.CurrentSpendListNet)

	legacy := m.GetGlobalBudgetStatus()
	assert.Equal(t, 13.0, legacy.CurrentSpend)
	assert.Equal(t, pricelist.NewAmount(15, 13), legacy.CurrentSpendListNet)

	data, err := json.Marshal(st)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"current_spend_list_net":{"list_cost":10,"net_cost":8,"savings":2}`)
}

// TestBudgetAlert_CarriesListNet: a cost alert carries the spend at list and
// net, and its email and Slack text say so when there are savings.
func TestBudgetAlert_CarriesListNet(t *testing.T) {
	status := &BudgetStatus{MaxBudget: 10, CurrentSpend: 12, BudgetUsed: 1.2, OverBudget: true,
		CurrentSpendListNet: pricelist.NewAmount(15, 12)}
	alert := budgetAlertFor("p", status)
	require.NotNil(t, alert)
	require.NotNil(t, alert.CurrentSpendListNet)
	assert.Equal(t, pricelist.NewAmount(15, 12), *alert.CurrentSpendListNet)

	n := NewBudgetAlertNotifier(DefaultBudgetAlertConfig(), aws.Config{})
	assert.Contains(t, n.formatEmailBody(alert), "Current Spend: $12.00 net (list $15.00, savings $3.00)")
	payload := n.buildSlackPayload(alert)
	fields := payload["attachments"].([]map[string]interface{})[0]["fields"].([]map[string]interface{})
	found := false
	for _, f := range fields {
		if f["title"] == "Current Spend" {
			found = true
			assert.Equal(t, "$12.00 net (list $15.00, savings $3.00)", f["value"])
		}
	}
	assert.True(t, found)

	// No savings: the spend alone, as before.
	status.CurrentSpendListNet = pricelist.NewAmount(12, 12)
	assert.Contains(t, n.formatEmailBody(budgetAlertFor("p", status)), "Current Spend: $12.00\n")

	// A volume alert has no spend to show.
	vol := budgetAlertFor("p", &BudgetStatus{MaxVolumeGB: 1, CurrentVolumeGB: 2, VolumeUsed: 2, OverVolume: true})
	require.NotNil(t, vol)
	assert.Nil(t, vol.CurrentSpendListNet)
}

// discountedRecord is a $10-list, $8-net record for project p.
func discountedRecord(tag string, at time.Time) CostRecord {
	return CostRecord{JobID: tag, FileName: tag, ProjectID: "p", Cost: 8, OriginalCost: 10, DiscountApplied: 2,
		Discounts: []string{"EDP"}, SizeGB: 1, Currency: "USD", Timestamp: at}
}

// TestLedgerTrim_CarriesListAndNet: records the cap trims carry forward both
// their list and net totals and the discounts' names (#1275, #1391).
func TestLedgerTrim_CarriesListAndNet(t *testing.T) {
	isolateBudgetStore(t)
	m, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	m.ledgerCap = 3
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		m.GetReporter().RecordCost(discountedRecord(fmt.Sprintf("r%d", i), base.AddDate(0, 0, i)))
		require.NoError(t, m.saveState())
	}
	want := pricelist.NewAmount(50, 40)
	assert.Equal(t, want, m.GetReporter().GetProjectAmount("p"))

	stored, _, err := localStore{}.Load()
	require.NoError(t, err)
	require.Len(t, stored.Records, 3)
	c := stored.Carried["p"]
	assert.Equal(t, 2, c.Records)
	assert.Equal(t, pricelist.NewAmount(20, 16), c.Amount(), "the trimmed records' list and net")
	assert.Equal(t, []string{"EDP"}, c.Discounts)

	reloaded, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	assert.Equal(t, want, reloaded.GetReporter().GetProjectAmount("p"), "after a reload, trimmed records included")
	assert.Equal(t, want, reloaded.GetReporter().TotalAmount())
	sum, err := reloaded.GetReporter().GetProjectSummary("p")
	require.NoError(t, err)
	assert.Equal(t, want, sum.TotalCostListNet)
	assert.Equal(t, sum.TotalCost, sum.TotalCostListNet.NetCost)
	assert.Equal(t, sum.TotalSavings, sum.TotalCostListNet.Savings)
	assert.Equal(t, pricelist.NewAmount(20, 16), sum.ByStorageClassListNet[CarriedForwardKey])
}

// TestMergeSave_ListNetNeitherLostNorDoubled: two processes on one store each
// record a discounted upload, one of them also changing a budget (#1339's
// per-field merge), and one saving twice, as a retry after a partial write
// does. A third process reads both records' list and net, once each.
func TestMergeSave_ListNetNeitherLostNorDoubled(t *testing.T) {
	for _, tt := range []struct {
		name  string
		store func() BudgetStore
	}{
		{"local", func() BudgetStore { return localStore{} }},
		{"s3", func() func() BudgetStore {
			s := newTestS3Store(newFakeS3())
			return func() BudgetStore { return s }
		}()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			isolateBudgetStore(t)
			store := tt.store()
			seed, err := newManagerWithStore(testCostConfig(), aws.Config{}, nil, store)
			require.NoError(t, err)
			require.NoError(t, seed.SetProjectBudget("p", 100, 50, 0.8, 0.75))

			a, err := newManagerWithStore(testCostConfig(), aws.Config{}, nil, store)
			require.NoError(t, err)
			b, err := newManagerWithStore(testCostConfig(), aws.Config{}, nil, store)
			require.NoError(t, err)
			a.saveWait, b.saveWait = noWait, noWait
			now := time.Now()

			a.GetReporter().RecordCost(discountedRecord("a", now.Add(-time.Minute)))
			require.NoError(t, a.saveState())
			b.GetReporter().RecordCost(discountedRecord("b", now))
			_, err = b.UpdateProjectBudget("p", BudgetLimitsUpdate{MaxBudget: ptr(200)})
			require.NoError(t, err)
			// A retried save of a's delta must not append its record again.
			d := diffLedger(fingerprintLedger(LedgerState{ProjectBudgets: a.currentState().ProjectBudgets}), a.currentState())
			require.NoError(t, saveMerged(store, d, noWait))

			fresh, err := newManagerWithStore(testCostConfig(), aws.Config{}, nil, store)
			require.NoError(t, err)
			assert.Equal(t, pricelist.NewAmount(20, 16), fresh.GetReporter().GetProjectAmount("p"), "both records, once each")
			assert.Equal(t, 16.0, fresh.GetReporter().GetProjectCosts("p"), "budgets read the net")
			pb := fresh.config.ProjectBudgets["p"]
			assert.Equal(t, 200.0, pb.MaxBudget, "b's budget change")
			assert.Equal(t, 50.0, pb.MaxVolumeGB, "the field b didn't change")
			st, err := fresh.GetProjectBudgetStatus("p")
			require.NoError(t, err)
			assert.Equal(t, pricelist.NewAmount(20, 16), st.CurrentSpendListNet)
		})
	}
}
