package cost

import (
	"context"
	"errors"
	"math"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// #3066: the budget gates, the texts that explain a refusal, and the
// statuses and alerts compared their sums with a budget exactly. 0.1 + 0.2
// is 0.30000000000000004 at run time, so an upload of $0.20 on $0.10 spent
// was refused as over a budget of $0.30, and the spend was reported over
// it. Each now compares as the forecast does (config.ProjectionExceeds): an
// amount is over its limit when it is over by more than its last bits, a
// billionth of the limit but never more than a millionth of a dollar or a
// GB, the precision the refusals give their amounts (#3059). An amount
// equal to its limit is under it, as before, and one over it by more than a
// millionth is always over it.

// sum3066 is a + b, added at run time: Go adds untyped constants exactly,
// so 0.1 + 0.2 written as constants is 0.3.
func sum3066(a, b float64) float64 { return a + b }

// noiseCases3066 are what each comparison is judged on: a, with b added at
// run time, against limit, and whether that is over it.
var noiseCases3066 = []struct {
	name     string
	a, b     float64
	limit    float64
	over     bool
	rounding bool // a + b is over limit in floating point, by its rounding alone
}{
	{"0.1 + 0.2 against 0.3, over it by its rounding", 0.1, 0.2, 0.3, false, true},
	{"1.1 + 2.2 against 3.3, over it by its rounding", 1.1, 2.2, 3.3, false, true},
	{"0.1 + 0.2 against itself", 0.1, 0.2, sum3066(0.1, 0.2), false, false},
	{"under", 0.1, 0.19, 0.3, false, false},
	{"0.000002 over", 0.1, 0.200002, 0.3, true, false},
	{"just over a millionth over a large limit", 4000, 1000.0000011, 5000, true, false},
	// The #3078 review: an amount, or a limit, that isn't a number can't be
	// judged, and is over, erring safe. It was refused where the gate read
	// "x <= limit admits", which a NaN isn't, and overLimit admitted it.
	{"a NaN amount", math.NaN(), 0.2, 0.3, true, false},
	{"an upload of NaN", 0.1, math.NaN(), 0.3, true, false},
	{"an infinite amount", math.Inf(1), 0.2, 0.3, true, false},
	{"a NaN limit", 0.1, 0.2, math.NaN(), true, false},
}

// TestBudgetComparisons_RoundingNoiseIsNotOver pins #3066 on every
// comparison of an amount with a budget or quota that takes its amount as a
// sum: the gates (cost and volume; a project's, the global ceiling, a budget
// period's and the legacy monthly budget), the refusals' texts, the
// statuses the alerts are raised on, and the overruns a deletion warns of.
func TestBudgetComparisons_RoundingNoiseIsNotOver(t *testing.T) {
	for _, c := range noiseCases3066 {
		if c.rounding {
			require.Greater(t, sum3066(c.a, c.b), c.limit, "%s: the sum is over the limit in floating point", c.name)
			require.Less(t, sum3066(c.a, c.b)-c.limit, 1e-15, "%s: by its rounding alone", c.name)
		}
	}
	rows := []struct {
		name string
		// judge is whether a, with b added, is judged over limit.
		judge func(t *testing.T, a, b, limit float64) bool
	}{
		// The gates: a recorded, and an upload of b.
		{"the gate: a project's cost budget", func(t *testing.T, a, b, limit float64) bool {
			m := noiseManager3066(t, nil)
			setProject3066(m, limit, 0, 0, 0)
			record3066(m, "p", a)
			return refused3066[*BudgetExceededError](t, m.CheckProjectBudget("p", b))
		}},
		{"the gate: the global cost ceiling", func(t *testing.T, a, b, limit float64) bool {
			m := noiseManager3066(t, nil)
			setGlobal3066(m, limit, 0, 0, 0)
			record3066(m, "", a)
			return refused3066[*BudgetExceededError](t, m.CheckProjectBudget("", b))
		}},
		{"the gate: a budget period's cost", func(t *testing.T, a, b, limit float64) bool {
			m := noiseManager3066(t, func(c *config.CostControlConfig) { c.BudgetPeriods = period3066(limit, 0, 0, 0) })
			record3066(m, "", a)
			return refused3066[*BudgetExceededError](t, m.CheckProjectBudget("", b))
		}},
		{"the gate: the legacy monthly budget", func(t *testing.T, a, b, limit float64) bool {
			m := noiseManager3066(t, func(c *config.CostControlConfig) { c.MaxMonthlyBudget = limit })
			record3066(m, "", a)
			return refused3066[*BudgetExceededError](t, m.CheckProjectBudget("", b))
		}},
		{"the gate: the legacy monthly budget's approval", func(t *testing.T, a, b, limit float64) bool {
			m := noiseManager3066(t, func(c *config.CostControlConfig) { c.MaxMonthlyBudget, c.RequireApprovalOver = limit, 1e6 })
			record3066(m, "", a)
			_, err := m.CheckCostApproval(context.Background(), "upload", b)
			if err != nil {
				judgedText3066(t, err.Error(), "operation would exceed monthly budget by")
			}
			return err != nil
		}},
		{"the gate: a project's volume quota", func(t *testing.T, a, b, limit float64) bool {
			m := noiseManager3066(t, nil)
			setProject3066(m, 0, limit, 0, 0)
			record3066(m, "p", a)
			return refused3066[*VolumeQuotaExceededError](t, m.CheckProjectVolumeQuota("p", b))
		}},
		{"the gate: the global volume ceiling", func(t *testing.T, a, b, limit float64) bool {
			m := noiseManager3066(t, nil)
			setGlobal3066(m, 0, limit, 0, 0)
			record3066(m, "", a)
			return refused3066[*VolumeQuotaExceededError](t, m.CheckProjectVolumeQuota("", b))
		}},
		{"the gate: a budget period's volume quota", func(t *testing.T, a, b, limit float64) bool {
			m := noiseManager3066(t, func(c *config.CostControlConfig) { c.BudgetPeriods = period3066(0, limit, 0, 0) })
			record3066(m, "", a)
			return refused3066[*VolumeQuotaExceededError](t, m.CheckProjectVolumeQuota("", b))
		}},

		// The texts: what a refusal says is over, of a recorded and b in
		// flight or existing.
		{"the refusal's text: the volume recorded and in flight", func(t *testing.T, a, b, limit float64) bool {
			e := &VolumeQuotaExceededError{ProjectID: "p", MaxVolumeGB: limit, CurrentVolumeGB: a, ReservedGB: b,
				ReservedUploads: 1, AdditionalGB: 1, ProjectedVolume: a + b + 1, Overage: a + b + 1 - limit}
			return saysOver3066(t, e.Error(), "the volume recorded and the uploads in flight reach")
		}},
		{"the refusal's text: existing data alone", func(t *testing.T, a, b, limit float64) bool {
			p := &Projection{Accrued: pricelist.Amount{NetCost: a}, Existing: pricelist.Amount{NetCost: b},
				New: pricelist.Amount{NetCost: 1}}
			e := &BudgetExceededError{ProjectID: "p", BudgetType: "project", MaxBudget: limit, Currency: "USD", Projection: p,
				ProjectedSpend: p.Total().NetCost, Overage: p.Total().NetCost - limit}
			return saysOver3066(t, e.Error(), "existing data alone reaches")
		}},
		{"the refusal's text: existing data and the uploads in flight", func(t *testing.T, a, b, limit float64) bool {
			p := &Projection{Accrued: pricelist.Amount{NetCost: a}, Reserved: pricelist.Amount{NetCost: b}, ReservedUploads: 1,
				New: pricelist.Amount{NetCost: 1}}
			e := &BudgetExceededError{ProjectID: "p", BudgetType: "project", MaxBudget: limit, Currency: "USD", Projection: p,
				ProjectedSpend: p.Total().NetCost, Overage: p.Total().NetCost - limit}
			return saysOver3066(t, e.Error(), "existing data and the uploads in flight reach")
		}},

		// The statuses the alerts are raised on: a and b recorded.
		{"a project's status: over its cost budget", func(t *testing.T, a, b, limit float64) bool {
			m := noiseManager3066(t, nil)
			setProject3066(m, limit, 0, 0, 0)
			return projectStatus3066(t, m, a, b).OverBudget
		}},
		{"a project's status: past its cost alert threshold", func(t *testing.T, a, b, limit float64) bool {
			m := noiseManager3066(t, nil)
			setProject3066(m, 2*limit, 0, 0.5, 0)
			return projectStatus3066(t, m, a, b).AlertTriggered
		}},
		{"a project's status: over its volume quota", func(t *testing.T, a, b, limit float64) bool {
			m := noiseManager3066(t, nil)
			setProject3066(m, 0, limit, 0, 0)
			return projectStatus3066(t, m, a, b).OverVolume
		}},
		{"a project's status: past its volume alert threshold", func(t *testing.T, a, b, limit float64) bool {
			m := noiseManager3066(t, nil)
			setProject3066(m, 0, 2*limit, 0, 0.5)
			return projectStatus3066(t, m, a, b).VolumeAlertTriggered
		}},
		{"the global ceiling's status: over its cost", func(t *testing.T, a, b, limit float64) bool {
			m := noiseManager3066(t, nil)
			setGlobal3066(m, limit, 0, 0, 0)
			return globalStatus3066(m, a, b).OverBudget
		}},
		{"the global ceiling's status: past its cost alert threshold", func(t *testing.T, a, b, limit float64) bool {
			m := noiseManager3066(t, nil)
			setGlobal3066(m, 2*limit, 0, 0.5, 0)
			return globalStatus3066(m, a, b).AlertTriggered
		}},
		{"the global ceiling's status: over its volume", func(t *testing.T, a, b, limit float64) bool {
			m := noiseManager3066(t, nil)
			setGlobal3066(m, 0, limit, 0, 0)
			return globalStatus3066(m, a, b).OverVolume
		}},
		{"the global ceiling's status: past its volume alert threshold", func(t *testing.T, a, b, limit float64) bool {
			m := noiseManager3066(t, nil)
			setGlobal3066(m, 0, 2*limit, 0, 0.5)
			return globalStatus3066(m, a, b).VolumeAlertTriggered
		}},
		{"a budget period's status: over its cost", func(t *testing.T, a, b, limit float64) bool {
			m := noiseManager3066(t, func(c *config.CostControlConfig) { c.BudgetPeriods = period3066(limit, 0, 0, 0) })
			return statusFlag3066(t, m, a, b, "over_budget")
		}},
		{"a budget period's status: past its cost alert threshold", func(t *testing.T, a, b, limit float64) bool {
			m := noiseManager3066(t, func(c *config.CostControlConfig) { c.BudgetPeriods = period3066(2*limit, 0, 0.5, 0) })
			return statusFlag3066(t, m, a, b, "alert_triggered")
		}},
		{"a budget period's status: over its volume quota", func(t *testing.T, a, b, limit float64) bool {
			m := noiseManager3066(t, func(c *config.CostControlConfig) { c.BudgetPeriods = period3066(0, limit, 0, 0) })
			return statusFlag3066(t, m, a, b, "over_volume")
		}},
		{"a budget period's status: past its volume alert threshold", func(t *testing.T, a, b, limit float64) bool {
			m := noiseManager3066(t, func(c *config.CostControlConfig) { c.BudgetPeriods = period3066(0, 2*limit, 0, 0.5) })
			return statusFlag3066(t, m, a, b, "volume_alert_triggered")
		}},
		{"the legacy monthly budget's status: over it", func(t *testing.T, a, b, limit float64) bool {
			m := noiseManager3066(t, func(c *config.CostControlConfig) { c.MaxMonthlyBudget = limit })
			return statusFlag3066(t, m, a, b, "over_budget")
		}},
		{"the legacy monthly budget's status: past its alert threshold", func(t *testing.T, a, b, limit float64) bool {
			m := noiseManager3066(t, func(c *config.CostControlConfig) { c.MaxMonthlyBudget, c.AlertThreshold = 2*limit, 0.5 })
			return statusFlag3066(t, m, a, b, "alert_triggered")
		}},

		// A deletion's overrun: a window accrued a + b, b of it booked.
		{"a deletion's overrun", func(t *testing.T, a, b, limit float64) bool {
			_, over := overrunOf("p", limit, &pricelist.Amount{NetCost: a + b}, pricelist.Amount{NetCost: b})
			return over
		}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			for _, c := range noiseCases3066 {
				t.Run(c.name, func(t *testing.T) {
					assert.Equal(t, c.over, row.judge(t, c.a, c.b, c.limit), "judged over")
				})
			}
		})
	}
}

// TestBudgetOverrun_CrossedByARoundingOver: a deletion's booking crossed
// its budget when the window was within it before the booking; a window at
// its limit but for its rounding was (#3066).
func TestBudgetOverrun_CrossedByARoundingOver(t *testing.T) {
	booked := pricelist.Amount{NetCost: 0.5}
	accrued := pricelist.Amount{NetCost: math.Nextafter(0.8, 1)}
	before := accrued.NetCost - booked.NetCost
	require.Greater(t, before, 0.3, "the window before the booking is over the limit in floating point")
	require.Less(t, before-0.3, 1e-15, "by its rounding alone")
	o, over := overrunOf("p", 0.3, &accrued, booked)
	require.True(t, over)
	assert.True(t, o.Crossed, "the booking crossed the budget")
}

// TestBudgetGates_RefuseWhatCantBeJudged pins the #3078 review: an upload
// whose cost, or volume, isn't a number is refused, through the window gate
// and the volume quota, as each refused it before #3066 ("x <= limit"
// admits, which a NaN isn't), and the cost budget, which admitted it ("x >
// limit" refuses); each says it can't be judged, and reads no NaN as an
// overage.
func TestBudgetGates_RefuseWhatCantBeJudged(t *testing.T) {
	nan := math.NaN()
	t.Run("the window gate", func(t *testing.T) {
		u := gatedUpload(config.StorageClassStandard, gib, 1)
		g := windowGate{project: "p", window: Window{Type: WindowLifetime}, budget: nan, currency: "USD"}
		err := g.check(AccrualLedger{}, projectedAt, [][]NewUpload{{u}}, nil)
		require.True(t, refused3066[*BudgetExceededError](t, err), "a NaN budget refuses")
		assert.Contains(t, err.Error(), "project budget can't be judged")
		assert.Contains(t, err.Error(), "its budget is NaN USD")

		// An upload whose cost isn't a number is refused before it is
		// projected, as one that isn't a cost.
		u.OneTime = pricelist.NewAmount(nan, nan)
		g.budget = 1
		err = g.check(AccrualLedger{}, projectedAt, [][]NewUpload{{u}}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "isn't a cost")
	})
	t.Run("a project's volume quota", func(t *testing.T) {
		m := noiseManager3066(t, nil)
		setProject3066(m, 0, 1, 0, 0)
		err := m.CheckProjectVolumeQuota("p", nan)
		require.True(t, refused3066[*VolumeQuotaExceededError](t, err), "refused")
		assert.Contains(t, err.Error(), "project volume quota can't be judged")
	})
	t.Run("a project's cost budget", func(t *testing.T) {
		m := noiseManager3066(t, nil)
		setProject3066(m, 1, 0, 0, 0)
		err := m.CheckProjectBudget("p", nan)
		require.True(t, refused3066[*BudgetExceededError](t, err), "refused")
		assert.Contains(t, err.Error(), "project budget can't be judged")
	})
	t.Run("overLimit", func(t *testing.T) {
		for _, c := range []struct {
			amount, limit float64
			over          bool
		}{
			{nan, 1, true}, {math.Inf(1), 1, true}, {math.Inf(-1), 1, true}, {1, nan, true},
			{math.Inf(1), math.Inf(1), true}, {1e300, math.Inf(1), false}, {1, math.Inf(-1), true},
		} {
			assert.Equal(t, c.over, overLimit(c.amount, c.limit), "%v against %v", c.amount, c.limit)
		}
	})
	t.Run("the legacy monthly budget's approval", func(t *testing.T) {
		m := noiseManager3066(t, func(c *config.CostControlConfig) { c.MaxMonthlyBudget, c.RequireApprovalOver = 1, 1e6 })
		_, err := m.CheckCostApproval(context.Background(), "upload", nan)
		require.Error(t, err)
		assert.NotRegexp(t, nonsense3066, err.Error())
		assert.Contains(t, err.Error(), "monthly budget can't be judged")
	})
}

// TestWindowBudgetComparisons_RoundingNoiseIsNotOver pins #3066 on the
// comparisons whose amount is a window's projection: the window gate, its
// refusal's "existing data alone", and the window total a hand-entered
// change warns of. Each is judged against a limit set from the amount: one
// bit under it, it, and 0.000002 under it.
func TestWindowBudgetComparisons_RoundingNoiseIsNotOver(t *testing.T) {
	existing := AccrualLedger{Entries: []AccrualEntry{minEntry("e", "p", config.StorageClassStandard, 10*gib, 1, day(2027, 1, 5))}}
	upload := [][]NewUpload{{gatedUpload(config.StorageClassStandard, gib, 1)}}
	gate := func(budget float64) error {
		g := windowGate{project: "p", window: Window{Type: WindowLifetime}, budget: budget, currency: "USD"}
		return g.check(existing, projectedAt, upload, nil)
	}
	probe := func(t *testing.T) *BudgetExceededError {
		t.Helper()
		var over *BudgetExceededError
		require.ErrorAs(t, gate(1e-12), &over)
		return over
	}
	hand := func(t *testing.T, budget float64) HandTotal {
		t.Helper()
		m := noiseManager3066(t, nil)
		m.config.ProjectBudgets = map[string]config.ProjectBudget{"p": {ProjectID: "p", MaxBudget: budget}}
		totals := m.handTotals(AccrualLedger{}, existing, projectedAt, []string{"p"})
		require.Len(t, totals, 1)
		return totals[0]
	}
	rows := []struct {
		name string
		// amount is what is judged; judge is whether it is judged over
		// limit.
		amount func(t *testing.T) float64
		judge  func(t *testing.T, limit float64) bool
	}{
		{"the window gate",
			func(t *testing.T) float64 { return probe(t).ProjectedSpend },
			func(t *testing.T, limit float64) bool { return refused3066[*BudgetExceededError](t, gate(limit)) }},
		{"the window gate's refusal: existing data alone",
			func(t *testing.T) float64 { return probe(t).Projection.WithoutUpload().NetCost },
			func(t *testing.T, limit float64) bool {
				err := gate(limit)
				require.Error(t, err, "the upload is over the limit")
				return strings.Contains(err.Error(), "existing data alone reaches")
			}},
		{"a hand-entered change's window total",
			func(t *testing.T) float64 { return hand(t, 1).After.NetCost },
			func(t *testing.T, limit float64) bool { return hand(t, limit).Over }},
	}
	limits := []struct {
		name  string
		limit func(amount float64) float64
		over  bool
	}{
		{"a bit under it", func(v float64) float64 { return math.Nextafter(v, 0) }, false},
		{"it", func(v float64) float64 { return v }, false},
		{"0.000002 under it", func(v float64) float64 { return v - 0.000002 }, true},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			amount := row.amount(t)
			require.Positive(t, amount)
			for _, l := range limits {
				t.Run("a limit "+l.name, func(t *testing.T) {
					assert.Equal(t, l.over, row.judge(t, l.limit(amount)), "judged over")
				})
			}
		})
	}
}

// noiseManager3066 is a Manager on a budget store of t's own, of
// testCostConfig, with set applied to its config once it is made: a NaN
// limit, which the config's and the store's checks refuse, is set so.
func noiseManager3066(t *testing.T, set func(*config.CostControlConfig)) *Manager {
	t.Helper()
	isolateBudgetStore(t)
	m, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	if set != nil {
		set(m.config)
	}
	return m
}

// setProject3066 sets project p's limits and thresholds in m's config.
func setProject3066(m *Manager, maxBudget, maxVolumeGB, alert, volumeAlert float64) {
	m.config.ProjectBudgets = map[string]config.ProjectBudget{"p": {ProjectID: "p", MaxBudget: maxBudget,
		MaxVolumeGB: maxVolumeGB, AlertThreshold: alert, VolumeAlertThreshold: volumeAlert}}
}

// setGlobal3066 sets the global ceiling's limits and thresholds in m's
// config.
func setGlobal3066(m *Manager, maxBudget, maxVolumeGB, alert, volumeAlert float64) {
	m.config.GlobalBudget = &config.GlobalBudget{MaxBudget: maxBudget, MaxVolumeGB: maxVolumeGB,
		AlertThreshold: alert, VolumeAlertThreshold: volumeAlert}
}

// nonsense3066 is how a refusal read an amount that isn't a number as an
// overage (the #3078 review): "overage=NaN USD", "NaN USD over its budget".
var nonsense3066 = regexp.MustCompile(`(NaN|Inf)( USD| GB)? over|overage=[-+]?(NaN|Inf)|by \$?[-+]?(NaN|Inf)`)

// judgedText3066 requires of text, a refusal's, that it says what refused
// it, said, or that an amount it compares can't be judged; and that it reads
// no amount that isn't a number as an overage.
func judgedText3066(t *testing.T, text, said string) {
	t.Helper()
	assert.NotRegexp(t, nonsense3066, text)
	if !strings.Contains(text, "can't be judged") {
		require.Contains(t, text, said)
	}
}

// saysOver3066 is whether text, a refusal's, says over, or that an amount it
// compares can't be judged, which is over (overLimit); it reads no amount
// that isn't a number as an overage.
func saysOver3066(t *testing.T, text, over string) bool {
	t.Helper()
	assert.NotRegexp(t, nonsense3066, text)
	return strings.Contains(text, over) || strings.Contains(text, "can't be judged")
}

// record3066 records v, as a cost and as a volume, for project, now.
func record3066(m *Manager, project string, v float64) {
	m.GetReporter().RecordCost(CostRecord{ProjectID: project, Cost: v, SizeGB: v, Timestamp: time.Now(), Currency: "USD"})
}

// period3066 is a monthly budget period, started a day ago, of the limits
// and thresholds given.
func period3066(maxBudget, maxVolumeGB, alert, volumeAlert float64) []config.BudgetPeriod {
	start := time.Now().AddDate(0, 0, -1)
	return []config.BudgetPeriod{{Type: config.BudgetPeriodMonthly, MaxBudget: maxBudget, MaxVolumeGB: maxVolumeGB,
		AlertThreshold: alert, VolumeAlertThreshold: volumeAlert, StartDate: &start}}
}

// projectStatus3066 is project p's status with a and b recorded.
func projectStatus3066(t *testing.T, m *Manager, a, b float64) *BudgetStatus {
	t.Helper()
	record3066(m, "p", a)
	record3066(m, "p", b)
	s, err := m.GetProjectBudgetStatus("p")
	require.NoError(t, err)
	return s
}

// globalStatus3066 is the global ceiling's status with a and b recorded.
func globalStatus3066(m *Manager, a, b float64) *BudgetStatus {
	record3066(m, "", a)
	record3066(m, "", b)
	return m.GetGlobalTeamBudgetStatus()
}

// statusFlag3066 is flag of GetBudgetStatus with a and b recorded.
func statusFlag3066(t *testing.T, m *Manager, a, b float64, flag string) bool {
	t.Helper()
	record3066(m, "", a)
	record3066(m, "", b)
	v, ok := m.GetBudgetStatus()[flag].(bool)
	require.True(t, ok, "%s is in the status", flag)
	return v
}

// refused3066 is whether err is a refusal, which must be an E.
func refused3066[E error](t *testing.T, err error) bool {
	t.Helper()
	if err == nil {
		return false
	}
	var e E
	require.True(t, errors.As(err, &e), "a refusal: %v", err)
	assert.NotRegexp(t, nonsense3066, err.Error())
	return true
}
