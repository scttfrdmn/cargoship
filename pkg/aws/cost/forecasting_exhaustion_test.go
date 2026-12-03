package cost

import (
	"log/slog"
	"math"
	"testing"
	"time"
	_ "time/tzdata" // America/Los_Angeles on a runner without a zoneinfo database

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// sawtoothDays is 30 days of spend averaging $10 a day in a 4-day cycle ($4,
// $8, $12, $16), so a line fits the cumulative spend with a residual standard
// error of about a third of a day's spend: the forecast crosses a budget on one
// day, with room to move the budget within that day.
func sawtoothDays() []float64 {
	costs := make([]float64, 30)
	for i := range costs {
		costs[i] = 4 + 4*float64(i%4)
	}
	return costs
}

// TestPredictBudgetExhaustion_ProbabilityOfRunningOut pins #1367. The
// exhaustion probability was Φ((remaining − spend)/margin): the chance the
// budget is NOT exhausted, at most 50% on the day the forecast says it runs
// out. And margin, the 95% interval's half-width, is 1.96σ, not σ. It is now
// Φ((spend − remaining)/σ), σ the half-width over 1.96: at least 50% on that
// day, and higher the further the forecast passes the budget.
//
// Each case puts the budget kσ below the forecast spend on a day with a
// published interval (7, 30 and 90 days out), so that day is the forecast
// exhaustion day and the probability is the standard normal Φ(k). Past the
// horizon, a budget kσ above the day-90 forecast leaves the chance it runs
// out within the 90 days anyway: Φ(−k), not 0.
//
// σ is the OLS prediction standard error (#1382). For this history, n = 30,
// x̄ = 14.5, Sxx = n(n²−1)/12 = 2247.5, the residual standard error se is
// 3.0554 and the slope (a day's forecast spend) is 10.0058, so with x₀ = 29+h,
//
//	σ(h) = se·√(1 + 1/30 + (14.5 + h)²/2247.5)
//	σ(7) = 3.0554·√(1.0333 + 0.2057) = 3.4010
//	σ(30) = 3.0554·√(1.0333 + 0.8811) = 4.2275
//	σ(90) = 3.0554·√(1.0333 + 4.8588) = 7.4166
//
// For the budget to run out on the day itself, kσ must stay under a day's
// spend: k < 10.0058/σ, which is 2.94, 2.37 and 1.35. So k = 2 is tried on
// days 7 and 30 only; on day 90, 2σ = 14.8 puts the budget under day 89's
// forecast spend. (With the old h²/Σxᵢ² term σ(90) was 4.2995, and k = 2 fit.)
func TestPredictBudgetExhaustion_ProbabilityOfRunningOut(t *testing.T) {
	fe := NewForecastEngine(reporterWithDays(t, sawtoothDays(), false))
	f, err := fe.GenerateForecast("p1364", ForecastModelLinear, 90)
	require.NoError(t, err)
	intervals := map[int]*ConfidenceInterval{7: f.Confidence7Days, 30: f.Confidence30Days, 90: f.Confidence90Days}

	// Φ(k) for the standard normal, from a table.
	phi := map[float64]float64{-3: 0.0013499, -1: 0.1586553, 0: 0.5, 0.5: 0.6914625, 1: 0.8413447, 2: 0.9772499}

	for _, tc := range []struct {
		day   int
		sigma float64 // from the derivation above
		ks    []float64
	}{
		{7, 3.4010, []float64{0, 0.5, 1, 2}},
		{30, 4.2275, []float64{0, 0.5, 1, 2}},
		{90, 7.4166, []float64{0, 0.5, 1}},
	} {
		day := tc.day
		ci := intervals[day]
		require.NotNil(t, ci, "the day-%d interval", day)
		sigma := (ci.UpperBound - ci.Prediction) / 1.96
		require.InDelta(t, tc.sigma, sigma, 1e-4, "σ on day %d", day)
		spend := f.DailyForecasts[day] - f.BaseCost
		prev := 0.0
		for _, k := range tc.ks {
			remaining := spend - k*sigma
			require.Greater(t, remaining, f.DailyForecasts[day-1]-f.BaseCost, "the budget must still run out on day %d", day)

			x, err := fe.PredictBudgetExhaustion("p1364", remaining, 0)
			require.NoError(t, err)
			require.Equal(t, day, x.DaysUntilExhaustion)
			assert.InDelta(t, phi[k], x.ExhaustionProbability, 1e-6,
				"day %d, the forecast %.1fσ past the budget: P(run out by then) = Φ(%.1f)", day, k, k)
			assert.GreaterOrEqual(t, x.ExhaustionProbability, 0.5, "day %d, %.1fσ: the forecast runs out that day", day, k)
			if k > 0 {
				assert.Greater(t, x.ExhaustionProbability, prev, "day %d: passing the budget by %.1fσ must be likelier to run out", day, k)
			}
			prev = x.ExhaustionProbability
		}
	}

	sigma90 := (f.Confidence90Days.UpperBound - f.Confidence90Days.Prediction) / 1.96
	spend90 := f.DailyForecasts[90] - f.BaseCost
	for _, k := range []float64{1, 3} {
		x, err := fe.PredictBudgetExhaustion("p1364", spend90+k*sigma90, 0)
		require.NoError(t, err)
		require.Equal(t, -1, x.DaysUntilExhaustion, "the forecast stays %.0fσ under the budget for 90 days", k)
		assert.InDelta(t, phi[-k], x.ExhaustionProbability, 1e-6, "the chance it runs out within 90 days anyway: Φ(−%.0f)", k)
	}
}

// TestPredictBudgetExhaustion_NoSpread pins the cases with no spread to take σ
// from (#1367). Two days fit a line exactly and leave no residual degrees of
// freedom, so the linear forecast has no interval: on the day the forecast
// reaches the budget, the probability is 0.5, the #1364 fallback; past the
// horizon it is 0. History lying exactly on a line has a zero-width interval,
// σ = 0: the probability is the limit of Φ((spend − remaining)/σ) as σ → 0 (1
// past the budget, ½ on it, 0 short of it), not 0.5. A tiny σ gives the same
// answer, so it no longer hangs on whether the residuals round to 0 ($10 a
// day) or to 1e-15 ($10.10 a day).
func TestPredictBudgetExhaustion_NoSpread(t *testing.T) {
	flat := func(perDay float64) []float64 {
		costs := make([]float64, 30)
		for i := range costs {
			costs[i] = perDay
		}
		return costs
	}
	for _, tc := range []struct {
		name      string
		costs     []float64
		remaining float64
		wantDays  int
		want      float64
	}{
		{"two days, runs out on day 3", []float64{10, 10}, 25, 3, 0.5},
		{"two days, outlasts the horizon", []float64{10, 10}, 2000, -1, 0},
		{"$10 a day, runs out on day 3", flat(10), 25, 3, 1},
		{"$10 a day, the forecast meets the budget on day 3", flat(10), 30, 3, 0.5},
		{"$10 a day, outlasts the horizon", flat(10), 2000, -1, 0},
		{"$10.10 a day, runs out on day 3", flat(10.1), 25, 3, 1},
		{"$10.10 a day, outlasts the horizon", flat(10.1), 2000, -1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x, err := NewForecastEngine(reporterWithDays(t, tc.costs, false)).PredictBudgetExhaustion("p1364", tc.remaining, 0)
			require.NoError(t, err)
			require.Equal(t, tc.wantDays, x.DaysUntilExhaustion)
			assert.InDelta(t, tc.want, x.ExhaustionProbability, 1e-9)
		})
	}
}

// TestExhaustionProbability_ByDay pins the shape of the probability that a
// budget has run out by each day of the forecast (#1367), for a budget the
// forecast spend meets on day 30. The history is a $40 upload every week on
// top of $5 a day, so a line fits the cumulative spend with a spread of more
// than a day's spend and the probability climbs over several days.
//
// The values, with σ the OLS prediction standard error (#1382): n = 30, x̄ =
// 14.5, Sxx = 2247.5, se = 11.9943 and a day's forecast spend (the slope)
// 10.6062. The forecast spend on day d passes the budget by 10.6062·(d − 30),
// so p(d) = Φ(10.6062·(d − 30)/σ(d)), with σ(d) = se·√(1 + 1/30 + (14.5 +
// d)²/2247.5):
//
//	d = 20: σ = 14.9949, z = −7.0732, p = 7.6e−13
//	d = 28: σ = 16.2566, z = −1.3048, p = 0.0960
//	d = 30: z = 0, p = 0.5
//	d = 32: σ = 16.9430, z = 1.2520, p = 0.8947
//	d = 40: σ = 18.4061, z = 5.7623, p = 1 − 4.2e−9
//
// The old h²/Σxᵢ² term gave σ(28) = 12.7218 and σ(32) = 12.8794, so p = 0.0477
// and 0.9502: too sure, two days either side.
func TestExhaustionProbability_ByDay(t *testing.T) {
	costs := make([]float64, 30)
	for i := range costs {
		costs[i] = 5
		if i%7 == 0 {
			costs[i] += 40
		}
	}
	f, err := NewForecastEngine(reporterWithDays(t, costs, false)).GenerateForecast("p1364", ForecastModelLinear, 90)
	require.NoError(t, err)
	const meets = 30
	remaining := f.DailyForecasts[meets] - f.BaseCost
	sigma := (f.Confidence30Days.UpperBound - f.Confidence30Days.Prediction) / 1.96
	require.Greater(t, sigma, f.DailyForecasts[meets]-f.DailyForecasts[meets-1], "σ should exceed a day's spend")

	p := make(map[int]float64, 90)
	for day := 1; day <= 90; day++ {
		v, ok := f.exhaustionProbability(day, remaining)
		require.True(t, ok, "day %d has a σ", day)
		p[day] = v
	}

	for _, tc := range []struct {
		name     string
		day      int
		min, max float64
	}{
		{"well before", meets - 10, 0, 1e-9},
		{"two days before", meets - 2, 0.0950, 0.0970},
		{"on the forecast exhaustion day", meets, 0.5, 0.5},
		{"two days after", meets + 2, 0.8940, 0.8955},
		{"well after", meets + 10, 1 - 1e-6, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.GreaterOrEqual(t, p[tc.day], tc.min, "day %d", tc.day)
			assert.LessOrEqual(t, p[tc.day], tc.max, "day %d", tc.day)
		})
	}
	t.Run("rises with time", func(t *testing.T) {
		for day := 2; day <= 90; day++ {
			assert.GreaterOrEqual(t, p[day], p[day-1], "day %d against day %d", day, day-1)
		}
		assert.Greater(t, p[meets+1], p[meets-1])
	})

	// The σ is the interval's: 1.96σ is the half-width on each interval's day.
	for day, ci := range map[int]*ConfidenceInterval{7: f.Confidence7Days, 30: f.Confidence30Days, 90: f.Confidence90Days} {
		assert.InDelta(t, ci.UpperBound-ci.Prediction, 1.96*f.stdErr[day], 1e-9, "day %d", day)
	}
}

// reporterWithDaysAt is reporterWithDays for a history that ends at now: one
// record a calendar day for each cost, the last at now.
func reporterWithDaysAt(t *testing.T, now time.Time, costs []float64) *CostReporter {
	t.Helper()
	r := NewCostReporter(&config.CostReportingConfig{Enabled: true}, nil, nil, slog.Default())
	for i, c := range costs {
		r.RecordCost(CostRecord{Timestamp: now.AddDate(0, 0, -(len(costs) - 1 - i)), Operation: "upload", Service: "s3",
			Region: "us-east-1", SizeGB: 0.1, Cost: c, Currency: "USD", ProjectID: "p1364"})
	}
	return r
}

// TestPredictBudgetExhaustion_CalendarDays pins #1382: BudgetExhaustionDate
// was now + day×24h, and a day across a DST change isn't 24 hours, so the date
// came out a day late after 23:00 on the eve of a spring-forward change, and a
// day early before 01:00 on the day of a fall-back one. It is now day calendar
// days after now (AddDate), on the engine's clock.
//
// The clock is set in America/Los_Angeles, whatever TZ the test runs under; in
// 2027 its clocks spring forward at 02:00 on Sunday 14 March and fall back at
// 02:00 on Sunday 7 November. The history is $10 a day for 30 days, so the
// forecast spend is $10 a day and a budget of $5, $25 or $95 runs out on day
// 1, 3 or 10.
func TestPredictBudgetExhaustion_CalendarDays(t *testing.T) {
	la, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	costs := make([]float64, 30)
	for i := range costs {
		costs[i] = 10
	}
	for _, tc := range []struct {
		name string
		now  time.Time
		want map[int]string // day → the date it falls on
	}{
		{"spring forward", time.Date(2027, time.March, 13, 23, 30, 0, 0, la),
			map[int]string{1: "2027-03-14", 3: "2027-03-16", 10: "2027-03-23"}},
		{"fall back", time.Date(2027, time.November, 7, 0, 30, 0, 0, la),
			map[int]string{1: "2027-11-08", 3: "2027-11-10", 10: "2027-11-17"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The premise: a 24-hour step from now lands on the wrong date.
			require.NotEqual(t, tc.want[1], tc.now.Add(24*time.Hour).Format("2006-01-02"))

			fe := NewForecastEngine(reporterWithDaysAt(t, tc.now, costs))
			fe.now = func() time.Time { return tc.now }
			for _, b := range []struct {
				remaining float64
				day       int
			}{{5, 1}, {25, 3}, {95, 10}} {
				x, err := fe.PredictBudgetExhaustion("p1364", b.remaining, 0)
				require.NoError(t, err)
				require.Equal(t, b.day, x.DaysUntilExhaustion, "$%.0f left", b.remaining)
				require.NotNil(t, x.BudgetExhaustionDate)
				assert.Equal(t, tc.want[b.day], x.BudgetExhaustionDate.Format("2006-01-02"), "day %d", b.day)
				assert.True(t, tc.now.AddDate(0, 0, b.day).Equal(*x.BudgetExhaustionDate), "day %d is now + %d calendar days, got %s",
					b.day, b.day, x.BudgetExhaustionDate)
			}

			x, err := fe.PredictBudgetExhaustion("p1364", 100, 150)
			require.NoError(t, err)
			require.Equal(t, 0, x.DaysUntilExhaustion)
			require.NotNil(t, x.BudgetExhaustionDate)
			assert.True(t, tc.now.Equal(*x.BudgetExhaustionDate), "a spent budget ran out now, on the engine's clock")
		})
	}
}

// TestLinearForecast_PredictionInterval pins #1382: the linear forecast's
// standard error for the day h days past the last day of history is the OLS
// prediction standard error, se·√(1 + 1/n + (x₀ − x̄)²/Sxx), with x₀ = n−1+h the
// day's index, x̄ the mean history index and Sxx = Σ(xᵢ − x̄)². It used
// se·√(1 + 1/n + h²/Σxᵢ²), which measures h from the last day rather than x₀
// from the middle of the history, and divides by the raw sum of squares, so the
// intervals came out too narrow, and more so the further out.
//
// The history is four days of $2, $1, $2, $1, a cumulative spend of y = 2, 3,
// 5, 6 at x = 0, 1, 2, 3, which works out by hand:
//
//	x̄ = 1.5, ȳ = 4, Sxx = 2.25 + 0.25 + 0.25 + 2.25 = 5
//	Sxy = (−1.5)(−2) + (−0.5)(−1) + (0.5)(1) + (1.5)(2) = 7
//	slope = 7/5 = 1.4, intercept = 4 − 1.4·1.5 = 1.9
//	fitted 1.9, 3.3, 4.7, 6.1; residuals 0.1, −0.3, 0.3, −0.1
//	SSR = 0.2, se² = SSR/(n−2) = 0.1
//	σ(h)² = 0.1·(1 + 1/4 + (1.5 + h)²/5) = 0.125 + (1.5 + h)²/50
//
// so σ(1)² = 0.125 + 0.125 = 0.25, σ(7)² = 0.125 + 1.445 = 1.57, σ(30)² =
// 0.125 + 19.845 = 19.97 and σ(90)² = 0.125 + 167.445 = 167.57. The old formula
// gave σ(1)² = 0.1·(1.25 + 1/14): σ = 0.364 rather than 0.5.
func TestLinearForecast_PredictionInterval(t *testing.T) {
	f, err := NewForecastEngine(reporterWithDays(t, []float64{2, 1, 2, 1}, false)).GenerateForecast("p1364", ForecastModelLinear, 90)
	require.NoError(t, err)
	require.Equal(t, 4, f.HistoricalDays)
	require.InDelta(t, 6.0, f.BaseCost, 1e-9)
	require.InDelta(t, 1.9+1.4*4, f.DailyForecasts[1], 1e-9, "the fitted line is y = 1.9 + 1.4x")

	sigma := func(h float64) float64 { return math.Sqrt(0.125 + (1.5+h)*(1.5+h)/50) }
	require.InDelta(t, 0.5, sigma(1), 1e-12)
	for _, tc := range []struct {
		day  int
		want float64 // σ², from the derivation above
	}{{1, 0.25}, {7, 1.57}, {30, 19.97}, {90, 167.57}} {
		assert.InDelta(t, math.Sqrt(tc.want), f.stdErr[tc.day], 1e-9, "σ on day %d", tc.day)
	}
	for day := 1; day <= 90; day++ {
		if !assert.InDelta(t, sigma(float64(day)), f.stdErr[day], 1e-9, "σ on day %d", day) {
			break
		}
	}

	// Each published interval is the day's forecast ± 1.96σ.
	for day, ci := range map[int]*ConfidenceInterval{7: f.Confidence7Days, 30: f.Confidence30Days, 90: f.Confidence90Days} {
		require.NotNil(t, ci, "the day-%d interval", day)
		assert.InDelta(t, 1.9+1.4*float64(3+day), ci.Prediction, 1e-9, "day %d", day)
		assert.InDelta(t, 1.96*sigma(float64(day)), ci.UpperBound-ci.Prediction, 1e-9, "day %d's half-width", day)
		assert.InDelta(t, ci.Prediction-1.96*sigma(float64(day)), ci.LowerBound, 1e-9, "day %d's lower bound", day)
	}
}
