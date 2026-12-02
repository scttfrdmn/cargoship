package cost

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sawtoothDays is 30 days of spend averaging $10 a day in a 4-day cycle ($4,
// $8, $12, $16), so a line fits the cumulative spend with a spread of about a
// third of a day's spend: the forecast crosses a budget on one day, with room
// to move the budget within that day.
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
func TestPredictBudgetExhaustion_ProbabilityOfRunningOut(t *testing.T) {
	fe := NewForecastEngine(reporterWithDays(t, sawtoothDays(), false))
	f, err := fe.GenerateForecast("p1364", ForecastModelLinear, 90)
	require.NoError(t, err)
	intervals := map[int]*ConfidenceInterval{7: f.Confidence7Days, 30: f.Confidence30Days, 90: f.Confidence90Days}

	// Φ(k) for the standard normal, from a table.
	phi := map[float64]float64{-3: 0.0013499, -1: 0.1586553, 0: 0.5, 0.5: 0.6914625, 1: 0.8413447, 2: 0.9772499}

	for _, day := range []int{7, 30, 90} {
		ci := intervals[day]
		require.NotNil(t, ci, "the day-%d interval", day)
		sigma := (ci.UpperBound - ci.Prediction) / 1.96
		require.Greater(t, sigma, 0.0)
		spend := f.DailyForecasts[day] - f.BaseCost
		prev := 0.0
		for _, k := range []float64{0, 0.5, 1, 2} {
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
		{"well before", meets - 10, 0, 1e-6},
		{"two days before", meets - 2, 0.01, 0.2},
		{"on the forecast exhaustion day", meets, 0.5, 0.5},
		{"two days after", meets + 2, 0.8, 0.99},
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
