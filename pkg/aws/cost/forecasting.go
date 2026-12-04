// Package cost provides budget forecasting and burn rate prediction
package cost

import (
	"fmt"
	"math"
	"time"
)

// ForecastModel represents different forecasting algorithms
type ForecastModel string

const (
	// ForecastModelLinear uses simple linear regression
	ForecastModelLinear ForecastModel = "linear"
	// ForecastModelExponential uses exponential smoothing
	ForecastModelExponential ForecastModel = "exponential"
	// ForecastModelMovingAverage uses weighted moving average
	ForecastModelMovingAverage ForecastModel = "moving_average"
	// ForecastModelEnsemble combines multiple models
	ForecastModelEnsemble ForecastModel = "ensemble"
)

// BurnRateAnalysis provides burn rate metrics and predictions
type BurnRateAnalysis struct {
	// Current burn rate metrics
	CurrentDailyRate   float64 `json:"current_daily_rate"`   // $/day
	CurrentWeeklyRate  float64 `json:"current_weekly_rate"`  // $/week
	CurrentMonthlyRate float64 `json:"current_monthly_rate"` // $/month

	// Historical burn rate statistics
	AverageDailyRate float64 `json:"average_daily_rate"`
	MinDailyRate     float64 `json:"min_daily_rate"`
	MaxDailyRate     float64 `json:"max_daily_rate"`
	StdDevDailyRate  float64 `json:"std_dev_daily_rate"`
	Volatility       float64 `json:"volatility"` // Coefficient of variation (stddev/mean)

	// Burn rate trends
	TrendDirection   string  `json:"trend_direction"`   // "increasing", "decreasing", "stable"
	TrendStrength    float64 `json:"trend_strength"`    // 0.0 to 1.0
	AccelerationRate float64 `json:"acceleration_rate"` // Change in burn rate per day

	// Forecasted burn rates
	PredictedDailyRate30Days float64 `json:"predicted_daily_rate_30_days"`
	PredictedDailyRate60Days float64 `json:"predicted_daily_rate_60_days"`
	PredictedDailyRate90Days float64 `json:"predicted_daily_rate_90_days"`

	// Confidence intervals (90%, 95%, 99%)
	ConfidenceIntervals map[int]*ConfidenceInterval `json:"confidence_intervals"`

	// PartialHistory is true when the analysed window reaches into records the
	// ledger cap trimmed and carried forward as totals (#1275). Those have no
	// per-day detail, so the rates here leave them out (#1291).
	PartialHistory bool `json:"partial_history,omitempty"`
}

// ConfidenceInterval represents prediction confidence bounds
type ConfidenceInterval struct {
	ConfidenceLevel int     `json:"confidence_level"` // 90, 95, 99
	LowerBound      float64 `json:"lower_bound"`
	UpperBound      float64 `json:"upper_bound"`
	Prediction      float64 `json:"prediction"`
}

// CostForecast represents predicted future costs
type CostForecast struct {
	Model          ForecastModel `json:"model"`
	GeneratedAt    time.Time     `json:"generated_at"`
	ForecastDays   int           `json:"forecast_days"`
	BaseCost       float64       `json:"base_cost"`       // Current total cost
	BaseDate       time.Time     `json:"base_date"`       // Date from which forecast is calculated
	HistoricalDays int           `json:"historical_days"` // Days of historical data used

	// Predicted costs at specific time points
	Predicted7Days  float64 `json:"predicted_7_days"`
	Predicted14Days float64 `json:"predicted_14_days"`
	Predicted30Days float64 `json:"predicted_30_days"`
	Predicted60Days float64 `json:"predicted_60_days"`
	Predicted90Days float64 `json:"predicted_90_days"`

	// Daily predictions (day -> predicted cumulative cost)
	DailyForecasts map[int]float64 `json:"daily_forecasts"`

	// Confidence intervals for key time points
	Confidence7Days  *ConfidenceInterval `json:"confidence_7_days"`
	Confidence30Days *ConfidenceInterval `json:"confidence_30_days"`
	Confidence90Days *ConfidenceInterval `json:"confidence_90_days"`

	// Model performance metrics
	ModelAccuracy        float64 `json:"model_accuracy"`          // 0.0 to 1.0
	MeanAbsoluteError    float64 `json:"mean_absolute_error"`     // MAE
	RootMeanSquaredError float64 `json:"root_mean_squared_error"` // RMSE
	R2Score              float64 `json:"r2_score"`                // Coefficient of determination

	// Budget impact analysis
	BudgetExhaustionDate *time.Time `json:"budget_exhaustion_date,omitempty"` // When budget will run out
	DaysUntilExhaustion  int        `json:"days_until_exhaustion"`
	// ExhaustionProbability (0.0 to 1.0) is the probability that the budget
	// has run out by BudgetExhaustionDate or, when the forecast stays within
	// the budget for the whole horizon (DaysUntilExhaustion -1), by the
	// horizon's last day (#1367). See PredictBudgetExhaustion.
	ExhaustionProbability float64 `json:"exhaustion_probability"`

	// PartialHistory is true when the look-back window reaches into records the
	// ledger cap trimmed and carried forward as totals (#1275). Those have no
	// per-day detail, so the history this forecast used leaves them out (#1291).
	PartialHistory bool `json:"partial_history,omitempty"`

	// stdErr maps a forecast day to the standard error of DailyForecasts[day],
	// the σ its 95% interval is ±1.96 of (#1367). Only the linear model sets
	// it, and not for two days of history, which leave no residual to take it
	// from. It isn't serialized: PredictBudgetExhaustion reads it from the
	// forecast it has just made.
	stdErr map[int]float64
}

// ForecastEngine generates cost forecasts using multiple models
type ForecastEngine struct {
	reporter *CostReporter
	// now is the engine's clock: time.Now, or a fixed time in a test (#1382).
	now func() time.Time
}

// NewForecastEngine creates a new forecast engine
func NewForecastEngine(reporter *CostReporter) *ForecastEngine {
	return &ForecastEngine{
		reporter: reporter,
		now:      time.Now,
	}
}

// AnalyzeBurnRate analyzes current and historical burn rates
func (fe *ForecastEngine) AnalyzeBurnRate(projectID string, days int) (*BurnRateAnalysis, error) {
	fe.reporter.mu.RLock()
	defer fe.reporter.mu.RUnlock()

	// Filter records for time period and project: days calendar days back,
	// so a DST change doesn't move the window's start by an hour (#1565).
	cutoffDate := fe.now().AddDate(0, 0, -days)
	var records []CostRecord
	for _, r := range fe.reporter.costs {
		if r.Timestamp.After(cutoffDate) {
			if projectID == "" || r.ProjectID == projectID {
				records = append(records, r)
			}
		}
	}

	if len(records) == 0 {
		return nil, fmt.Errorf("no cost records found for burn rate analysis")
	}

	// Daily costs over every calendar day since the first record, idle days
	// at 0 (#1443): the rates are per calendar day, not per day with spend.
	type dailyCost struct {
		date string
		cost float64
	}
	series, dailyCosts := fe.calendarSeries(records)
	costs := make([]dailyCost, len(series))
	for i, day := range series {
		costs[i] = dailyCost{date: day, cost: dailyCosts[day]}
	}

	// Calculate burn rate statistics
	analysis := &BurnRateAnalysis{
		ConfidenceIntervals: make(map[int]*ConfidenceInterval),
		PartialHistory:      fe.reporter.carriedOverlapsLocked(projectID, cutoffDate, time.Time{}),
	}

	// Average daily rate
	totalCost := 0.0
	rates := make([]float64, len(costs))
	for i, c := range costs {
		rates[i] = c.cost
		totalCost += c.cost
	}
	analysis.AverageDailyRate = totalCost / float64(len(costs))

	// Current rates (last 1, 7, 30 days)
	if len(costs) > 0 {
		analysis.CurrentDailyRate = costs[len(costs)-1].cost
	}
	if len(costs) >= 7 {
		weekTotal := 0.0
		for i := len(costs) - 7; i < len(costs); i++ {
			weekTotal += costs[i].cost
		}
		analysis.CurrentWeeklyRate = weekTotal
	}
	if len(costs) >= 30 {
		monthTotal := 0.0
		for i := len(costs) - 30; i < len(costs); i++ {
			monthTotal += costs[i].cost
		}
		analysis.CurrentMonthlyRate = monthTotal
	}

	// Min/max rates
	analysis.MinDailyRate = rates[0]
	analysis.MaxDailyRate = rates[0]
	for _, r := range rates {
		if r < analysis.MinDailyRate {
			analysis.MinDailyRate = r
		}
		if r > analysis.MaxDailyRate {
			analysis.MaxDailyRate = r
		}
	}

	// Standard deviation and volatility
	sumSquaredDiff := 0.0
	for _, r := range rates {
		diff := r - analysis.AverageDailyRate
		sumSquaredDiff += diff * diff
	}
	analysis.StdDevDailyRate = math.Sqrt(sumSquaredDiff / float64(len(rates)))
	if analysis.AverageDailyRate > 0 {
		analysis.Volatility = analysis.StdDevDailyRate / analysis.AverageDailyRate
	}

	// Trend analysis using linear regression
	n := float64(len(rates))
	sumX := 0.0
	sumY := 0.0
	sumXY := 0.0
	sumX2 := 0.0
	for i, r := range rates {
		x := float64(i)
		y := r
		sumX += x
		sumY += y
		sumXY += x * y
		sumX2 += x * x
	}

	// Calculate slope (trend). #1364: one day of history has no x-range, and
	// the slope was 0/0 = NaN, which --json can't encode. There is no trend to
	// fit: the slope is 0 and the direction says why.
	slope := 0.0
	denom := n*sumX2 - sumX*sumX
	if denom != 0 {
		slope = (n*sumXY - sumX*sumY) / denom
	}
	analysis.AccelerationRate = slope

	// Determine trend direction and strength. #1364: a zero average rate (no
	// recorded cost) made the strength 0/0; a zero slope is stable.
	switch {
	case denom == 0:
		analysis.TrendDirection = TrendInsufficientData
	case slope == 0 || math.Abs(slope) < 0.01*analysis.AverageDailyRate:
		analysis.TrendDirection = "stable"
	case slope > 0:
		analysis.TrendDirection = "increasing"
		analysis.TrendStrength = trendStrength(slope, analysis.AverageDailyRate)
	default:
		analysis.TrendDirection = "decreasing"
		analysis.TrendStrength = trendStrength(slope, analysis.AverageDailyRate)
	}

	// Predict future burn rates using linear extrapolation
	intercept := (sumY - slope*sumX) / n
	analysis.PredictedDailyRate30Days = intercept + slope*float64(len(rates)+30)
	analysis.PredictedDailyRate60Days = intercept + slope*float64(len(rates)+60)
	analysis.PredictedDailyRate90Days = intercept + slope*float64(len(rates)+90)

	// Calculate confidence intervals (using normal distribution assumption)
	// 90% = 1.645 * stddev, 95% = 1.96 * stddev, 99% = 2.576 * stddev
	confidenceLevels := map[int]float64{
		90: 1.645,
		95: 1.96,
		99: 2.576,
	}

	for level, z := range confidenceLevels {
		margin := z * analysis.StdDevDailyRate
		analysis.ConfidenceIntervals[level] = &ConfidenceInterval{
			ConfidenceLevel: level,
			LowerBound:      math.Max(0, analysis.AverageDailyRate-margin),
			UpperBound:      analysis.AverageDailyRate + margin,
			Prediction:      analysis.AverageDailyRate,
		}
	}

	analysis.dropNonFinite()
	return analysis, nil
}

// TrendInsufficientData is BurnRateAnalysis.TrendDirection when the history
// holds a single day, so there is no trend to fit: AccelerationRate and
// TrendStrength are 0 and the predictions are that day's rate (#1364).
const TrendInsufficientData = "insufficient_data"

// trendStrength is the trend's strength, |slope| relative to the average daily
// rate, capped at 1; 0 when the average is 0.
func trendStrength(slope, avg float64) float64 {
	if avg <= 0 {
		return 0
	}
	return math.Min(1.0, math.Abs(slope)/avg)
}

// finite returns v, or 0 when it is NaN or ±Inf. It is the last guard before
// JSON, which can't encode either (#1364).
func finite(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

// finiteInterval returns ci, or nil (null in JSON) when any bound is NaN or
// ±Inf: an interval that can't be computed is absent, not 0 (#1364).
func finiteInterval(ci *ConfidenceInterval) *ConfidenceInterval {
	if ci == nil {
		return nil
	}
	for _, v := range []float64{ci.LowerBound, ci.UpperBound, ci.Prediction} {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil
		}
	}
	return ci
}

// dropNonFinite is the last guard on a burn-rate analysis before it reaches
// JSON (#1364). The known cases (one day, a zero average) are handled where
// they arise; this keeps any other NaN or ±Inf from failing the encoding: such
// a rate reads 0, and such a confidence interval is left out.
func (a *BurnRateAnalysis) dropNonFinite() {
	for _, p := range []*float64{
		&a.CurrentDailyRate, &a.CurrentWeeklyRate, &a.CurrentMonthlyRate,
		&a.AverageDailyRate, &a.MinDailyRate, &a.MaxDailyRate, &a.StdDevDailyRate, &a.Volatility,
		&a.TrendStrength, &a.AccelerationRate,
		&a.PredictedDailyRate30Days, &a.PredictedDailyRate60Days, &a.PredictedDailyRate90Days,
	} {
		*p = finite(*p)
	}
	for level, ci := range a.ConfidenceIntervals {
		if finiteInterval(ci) == nil {
			delete(a.ConfidenceIntervals, level)
		}
	}
}

// dropNonFinite is the last guard on a forecast before it reaches JSON
// (#1364), as for BurnRateAnalysis: a NaN or ±Inf figure reads 0, and a
// confidence interval with one is null.
func (f *CostForecast) dropNonFinite() {
	for _, p := range []*float64{
		&f.BaseCost, &f.Predicted7Days, &f.Predicted14Days, &f.Predicted30Days, &f.Predicted60Days, &f.Predicted90Days,
		&f.ModelAccuracy, &f.MeanAbsoluteError, &f.RootMeanSquaredError, &f.R2Score, &f.ExhaustionProbability,
	} {
		*p = finite(*p)
	}
	for day, v := range f.DailyForecasts {
		f.DailyForecasts[day] = finite(v)
	}
	f.Confidence7Days = finiteInterval(f.Confidence7Days)
	f.Confidence30Days = finiteInterval(f.Confidence30Days)
	f.Confidence90Days = finiteInterval(f.Confidence90Days)
}

// GenerateForecast creates a cost forecast using the specified model
func (fe *ForecastEngine) GenerateForecast(projectID string, model ForecastModel, days int) (*CostForecast, error) {
	var (
		forecast *CostForecast
		err      error
	)
	switch model {
	case ForecastModelLinear:
		forecast, err = fe.generateLinearForecast(projectID, days)
	case ForecastModelExponential:
		forecast, err = fe.generateExponentialForecast(projectID, days)
	case ForecastModelMovingAverage:
		forecast, err = fe.generateMovingAverageForecast(projectID, days)
	case ForecastModelEnsemble:
		forecast, err = fe.generateEnsembleForecast(projectID, days)
	default:
		return nil, fmt.Errorf("unsupported forecast model: %s", model)
	}
	if err != nil {
		return nil, err
	}
	fe.reporter.mu.RLock()
	forecast.PartialHistory = fe.reporter.carriedOverlapsLocked(projectID, fe.historyStart(), time.Time{})
	fe.reporter.mu.RUnlock()
	forecast.dropNonFinite()
	return forecast, nil
}

// dailyPoint is one calendar day of the cost series: the cost incurred that
// day and the running cumulative total through that day.
type dailyPoint struct {
	day        string
	dayCost    float64
	cumulative float64
}

// forecastHistoricalDays is the look-back window all forecast models train on.
const forecastHistoricalDays = 90

// historyStart is where the forecasts' history starts: forecastHistoricalDays
// calendar days before the engine's now. It was 90×24 hours back, which across
// a DST change is an hour off the calendar days the series is bucketed by
// (#1565). The series and its PartialHistory check both start here.
func (fe *ForecastEngine) historyStart() time.Time {
	return fe.now().AddDate(0, 0, -forecastHistoricalDays)
}

// buildDailySeries aggregates the reporter's raw cost records into an ordered,
// de-duplicated per-day series (oldest first) for the given project over the
// look-back window. It acquires the reporter read lock itself, so callers must
// not already hold it.
func (fe *ForecastEngine) buildDailySeries(projectID string) ([]dailyPoint, error) {
	fe.reporter.mu.RLock()
	defer fe.reporter.mu.RUnlock()

	cutoffDate := fe.historyStart()
	var records []CostRecord
	for _, r := range fe.reporter.costs {
		if r.Timestamp.After(cutoffDate) {
			if projectID == "" || r.ProjectID == projectID {
				records = append(records, r)
			}
		}
	}
	if len(records) == 0 {
		return nil, fmt.Errorf("no historical cost records found")
	}

	order, dailyCosts := fe.calendarSeries(records)
	points := make([]dailyPoint, 0, len(order))
	cumulative := 0.0
	for _, day := range order {
		cumulative += dailyCosts[day]
		points = append(points, dailyPoint{day: day, dayCost: dailyCosts[day], cumulative: cumulative})
	}
	return points, nil
}

// calendarSeries returns every calendar day from the first of records' to
// yesterday, or to the last record's day if later, oldest first, and each
// day's cost: 0 on a day with no record (#1443). The models index the series
// by day, so a series of only the days with records ran idle days together,
// and $10 on three days 30 days apart forecast as $10 a day. Every complete
// day counts; today, not over yet, counts only once it has a record. Days are
// in the engine clock's time zone, and stepped with AddDate, so a DST change
// neither skips nor repeats one.
func (fe *ForecastEngine) calendarSeries(records []CostRecord) ([]string, map[string]float64) {
	const layout = "2006-01-02"
	now := fe.now()
	loc := now.Location()
	costs := make(map[string]float64)
	first, last := now, now.AddDate(0, 0, -1)
	for i, r := range records {
		t := r.Timestamp.In(loc)
		costs[t.Format(layout)] += r.Cost
		if i == 0 || t.Before(first) {
			first = t
		}
		if t.After(last) {
			last = t
		}
	}
	y, m, d := first.Date()
	start := time.Date(y, m, d, 0, 0, 0, 0, loc)
	end := last.Format(layout)
	var days []string
	for i := 0; ; i++ {
		day := start.AddDate(0, 0, i).Format(layout)
		days = append(days, day)
		if day >= end {
			return days, costs
		}
	}
}

// fitMetrics returns the R², MAE and RMSE of a fitted series against actuals.
func fitMetrics(actual, fitted []float64) (r2, mae, rmse float64) {
	n := len(actual)
	if n == 0 {
		return 0, 0, 0
	}
	mean := 0.0
	for _, a := range actual {
		mean += a
	}
	mean /= float64(n)

	var ssTotal, ssResidual, sumAbs, sumSq float64
	for i := range actual {
		res := actual[i] - fitted[i]
		diff := actual[i] - mean
		ssTotal += diff * diff
		ssResidual += res * res
		sumAbs += math.Abs(res)
		sumSq += res * res
	}
	if ssTotal > 0 {
		r2 = 1 - ssResidual/ssTotal
	}
	mae = sumAbs / float64(n)
	rmse = math.Sqrt(sumSq / float64(n))
	return r2, mae, rmse
}

// setKeyPredictions copies the daily cumulative forecasts into the named
// time-point fields (7/14/30/60/90 days) that are within the horizon.
func setKeyPredictions(f *CostForecast) {
	if f.ForecastDays >= 7 {
		f.Predicted7Days = f.DailyForecasts[7]
	}
	if f.ForecastDays >= 14 {
		f.Predicted14Days = f.DailyForecasts[14]
	}
	if f.ForecastDays >= 30 {
		f.Predicted30Days = f.DailyForecasts[30]
	}
	if f.ForecastDays >= 60 {
		f.Predicted60Days = f.DailyForecasts[60]
	}
	if f.ForecastDays >= 90 {
		f.Predicted90Days = f.DailyForecasts[90]
	}
}

// growingConfidence builds a 95% interval whose width grows with the square
// root of the forecast horizon (random-walk style), from an in-sample residual
// standard error.
func growingConfidence(prediction, stdError float64, horizon int) *ConfidenceInterval {
	const z = 1.96
	margin := z * stdError * math.Sqrt(float64(horizon))
	return &ConfidenceInterval{
		ConfidenceLevel: 95,
		Prediction:      prediction,
		LowerBound:      math.Max(0, prediction-margin),
		UpperBound:      prediction + margin,
	}
}

// setGrowingConfidence populates the 7/30/90-day confidence intervals from a
// single residual standard error, widening with the horizon.
func setGrowingConfidence(f *CostForecast, stdError float64) {
	if f.ForecastDays >= 7 {
		f.Confidence7Days = growingConfidence(f.Predicted7Days, stdError, 7)
	}
	if f.ForecastDays >= 30 {
		f.Confidence30Days = growingConfidence(f.Predicted30Days, stdError, 30)
	}
	if f.ForecastDays >= 90 {
		f.Confidence90Days = growingConfidence(f.Predicted90Days, stdError, 90)
	}
}

// generateLinearForecast uses linear regression for forecasting
func (fe *ForecastEngine) generateLinearForecast(projectID string, forecastDays int) (*CostForecast, error) {
	costs, err := fe.buildDailySeries(projectID)
	if err != nil {
		return nil, err
	}

	if len(costs) < 2 {
		return nil, fmt.Errorf("insufficient historical data for forecasting (need at least 2 days)")
	}

	// Linear regression: y = mx + b
	// where x = day index, y = cumulative cost
	n := float64(len(costs))
	sumX := 0.0
	sumY := 0.0
	sumXY := 0.0
	sumX2 := 0.0
	for i, c := range costs {
		x := float64(i)
		y := c.cumulative
		sumX += x
		sumY += y
		sumXY += x * y
		sumX2 += x * x
	}

	slope := (n*sumXY - sumX*sumY) / (n*sumX2 - sumX*sumX)
	intercept := (sumY - slope*sumX) / n

	// Create forecast
	forecast := &CostForecast{
		Model:          ForecastModelLinear,
		GeneratedAt:    fe.now(),
		ForecastDays:   forecastDays,
		BaseCost:       costs[len(costs)-1].cumulative,
		BaseDate:       fe.now(),
		HistoricalDays: len(costs),
		DailyForecasts: make(map[int]float64),
	}

	// Generate daily forecasts
	baseIndex := float64(len(costs) - 1)
	for day := 1; day <= forecastDays; day++ {
		predictedCost := intercept + slope*float64(baseIndex+float64(day))
		forecast.DailyForecasts[day] = predictedCost
	}

	// Set specific time point predictions
	if forecastDays >= 7 {
		forecast.Predicted7Days = intercept + slope*(baseIndex+7)
	}
	if forecastDays >= 14 {
		forecast.Predicted14Days = intercept + slope*(baseIndex+14)
	}
	if forecastDays >= 30 {
		forecast.Predicted30Days = intercept + slope*(baseIndex+30)
	}
	if forecastDays >= 60 {
		forecast.Predicted60Days = intercept + slope*(baseIndex+60)
	}
	if forecastDays >= 90 {
		forecast.Predicted90Days = intercept + slope*(baseIndex+90)
	}

	// Calculate confidence intervals
	// Standard error of prediction
	sumSquaredResiduals := 0.0
	for i, c := range costs {
		predicted := intercept + slope*float64(i)
		residual := c.cumulative - predicted
		sumSquaredResiduals += residual * residual
	}
	// #1364: two days fit the line exactly and leave no residual degrees of
	// freedom (n-2 = 0), so the standard error was 0/0 = NaN. There is then no
	// confidence interval: the Confidence fields stay nil (null in JSON).
	stdError := 0.0
	if n > 2 {
		stdError = math.Sqrt(sumSquaredResiduals / (n - 2))
	}
	// predictionSE is the standard error of the forecast h days out: the OLS
	// prediction standard error se·√(1 + 1/n + (x₀ − x̄)²/Sxx), at the day's
	// index x₀ = baseIndex + h, with x̄ the mean index and Sxx = Σ(xᵢ − x̄)²
	// (#1382). It used h²/Σxᵢ² for the last term, which measures h from the last
	// day of history rather than x₀ from its middle and divides by the raw sum
	// of squares, so the intervals came out too narrow, the more so the further
	// out.
	//
	// The intervals are approximate even so. The formula assumes independent
	// errors around the line, and the residuals of a cumulative series aren't
	// independent: each day's total carries every earlier day's, so neighbouring
	// residuals move together and se understates the spread. The 95% intervals
	// also take z = 1.96, where a t with n−2 degrees of freedom is wider for a
	// short history. Forecasting is experimental (docs/guides/cost/management.md).
	meanX := sumX / n
	sxx := sumX2 - sumX*meanX
	predictionSE := func(h float64) float64 {
		d := baseIndex + h - meanX
		return stdError * math.Sqrt(1+1/n+d*d/sxx)
	}
	if n > 2 {
		forecast.stdErr = make(map[int]float64, forecastDays)
		for day := 1; day <= forecastDays; day++ {
			forecast.stdErr[day] = predictionSE(float64(day))
		}
	}

	// Confidence intervals at key time points (95% confidence, z = 1.96)
	z := 1.96
	if n > 2 && forecastDays >= 7 {
		margin := z * predictionSE(7)
		forecast.Confidence7Days = &ConfidenceInterval{
			ConfidenceLevel: 95,
			Prediction:      forecast.Predicted7Days,
			LowerBound:      math.Max(0, forecast.Predicted7Days-margin),
			UpperBound:      forecast.Predicted7Days + margin,
		}
	}
	if n > 2 && forecastDays >= 30 {
		margin := z * predictionSE(30)
		forecast.Confidence30Days = &ConfidenceInterval{
			ConfidenceLevel: 95,
			Prediction:      forecast.Predicted30Days,
			LowerBound:      math.Max(0, forecast.Predicted30Days-margin),
			UpperBound:      forecast.Predicted30Days + margin,
		}
	}
	if n > 2 && forecastDays >= 90 {
		margin := z * predictionSE(90)
		forecast.Confidence90Days = &ConfidenceInterval{
			ConfidenceLevel: 95,
			Prediction:      forecast.Predicted90Days,
			LowerBound:      math.Max(0, forecast.Predicted90Days-margin),
			UpperBound:      forecast.Predicted90Days + margin,
		}
	}

	// Calculate R² score (coefficient of determination)
	meanY := sumY / n
	ssTotal := 0.0
	ssResidual := 0.0
	for i, c := range costs {
		predicted := intercept + slope*float64(i)
		diff1 := c.cumulative - meanY
		diff2 := c.cumulative - predicted
		ssTotal += diff1 * diff1
		ssResidual += diff2 * diff2
	}
	if ssTotal > 0 {
		forecast.R2Score = 1 - (ssResidual / ssTotal)
		forecast.ModelAccuracy = math.Max(0, forecast.R2Score) // Clamp to 0-1
	}

	// MAE and RMSE
	sumAbsError := 0.0
	sumSquaredError := 0.0
	for i, c := range costs {
		predicted := intercept + slope*float64(i)
		error := math.Abs(c.cumulative - predicted)
		sumAbsError += error
		sumSquaredError += error * error
	}
	forecast.MeanAbsoluteError = sumAbsError / n
	forecast.RootMeanSquaredError = math.Sqrt(sumSquaredError / n)

	return forecast, nil
}

// Holt's double exponential smoothing parameters.
const (
	holtAlpha = 0.3 // level smoothing factor
	holtBeta  = 0.1 // trend smoothing factor
)

// generateExponentialForecast forecasts with Holt's double exponential smoothing
// (level + trend) over the per-day cost series. Unlike linear regression, it
// weights recent observations more heavily, so it tracks changes in the recent
// burn rate rather than fitting the whole history equally.
func (fe *ForecastEngine) generateExponentialForecast(projectID string, forecastDays int) (*CostForecast, error) {
	costs, err := fe.buildDailySeries(projectID)
	if err != nil {
		return nil, err
	}
	if len(costs) < 2 {
		return nil, fmt.Errorf("insufficient historical data for forecasting (need at least 2 days)")
	}

	// Initialize level to the first observation and trend to the first delta.
	level := costs[0].dayCost
	trend := costs[1].dayCost - costs[0].dayCost

	// One-step-ahead in-sample fit for accuracy metrics (on daily cost).
	actual := make([]float64, 0, len(costs)-1)
	fitted := make([]float64, 0, len(costs)-1)
	for i := 1; i < len(costs); i++ {
		forecastOne := level + trend // one-step-ahead prediction for day i
		actual = append(actual, costs[i].dayCost)
		fitted = append(fitted, forecastOne)

		prevLevel := level
		level = holtAlpha*costs[i].dayCost + (1-holtAlpha)*(level+trend)
		trend = holtBeta*(level-prevLevel) + (1-holtBeta)*trend
	}

	base := costs[len(costs)-1].cumulative
	forecast := &CostForecast{
		Model:          ForecastModelExponential,
		GeneratedAt:    fe.now(),
		ForecastDays:   forecastDays,
		BaseCost:       base,
		BaseDate:       fe.now(),
		HistoricalDays: len(costs),
		DailyForecasts: make(map[int]float64),
	}

	// Project forward: daily cost h steps out is level + h*trend (clamped at 0),
	// accumulated onto the current cumulative total.
	cumulative := base
	for day := 1; day <= forecastDays; day++ {
		dayCost := math.Max(0, level+trend*float64(day))
		cumulative += dayCost
		forecast.DailyForecasts[day] = cumulative
	}

	setKeyPredictions(forecast)
	r2, mae, rmse := fitMetrics(actual, fitted)
	forecast.R2Score = r2
	forecast.ModelAccuracy = math.Max(0, r2)
	forecast.MeanAbsoluteError = mae
	forecast.RootMeanSquaredError = rmse
	setGrowingConfidence(forecast, rmse)

	return forecast, nil
}

// maWindow is the trailing window (days) for the weighted moving average.
const maWindow = 7

// generateMovingAverageForecast forecasts with an exponentially-weighted moving
// average over the trailing 7-day daily-cost window. It projects the most
// recent smoothed burn rate flat into the future, so — unlike the trend-bearing
// linear and exponential models — its daily cost is constant and it reacts
// quickly to the latest days while ignoring older history.
func (fe *ForecastEngine) generateMovingAverageForecast(projectID string, forecastDays int) (*CostForecast, error) {
	costs, err := fe.buildDailySeries(projectID)
	if err != nil {
		return nil, err
	}
	if len(costs) < 2 {
		return nil, fmt.Errorf("insufficient historical data for forecasting (need at least 2 days)")
	}

	// weightedMA returns the exponentially-weighted average of the daily costs
	// in costs[:end] over the trailing maWindow, most-recent weighted highest.
	weightedMA := func(end int) float64 {
		start := end - maWindow
		if start < 0 {
			start = 0
		}
		var weightedSum, weightTotal float64
		for i := start; i < end; i++ {
			// Exponential weights: most recent day (i == end-1) gets weight 1,
			// each older day is discounted by another factor of 0.7.
			w := math.Pow(0.7, float64(end-1-i))
			weightedSum += w * costs[i].dayCost
			weightTotal += w
		}
		if weightTotal == 0 {
			return 0
		}
		return weightedSum / weightTotal
	}

	// One-step-ahead in-sample fit for accuracy metrics.
	actual := make([]float64, 0, len(costs)-1)
	fitted := make([]float64, 0, len(costs)-1)
	for i := 1; i < len(costs); i++ {
		actual = append(actual, costs[i].dayCost)
		fitted = append(fitted, weightedMA(i))
	}

	base := costs[len(costs)-1].cumulative
	projected := math.Max(0, weightedMA(len(costs))) // flat projected daily cost

	forecast := &CostForecast{
		Model:          ForecastModelMovingAverage,
		GeneratedAt:    fe.now(),
		ForecastDays:   forecastDays,
		BaseCost:       base,
		BaseDate:       fe.now(),
		HistoricalDays: len(costs),
		DailyForecasts: make(map[int]float64),
	}

	cumulative := base
	for day := 1; day <= forecastDays; day++ {
		cumulative += projected
		forecast.DailyForecasts[day] = cumulative
	}

	setKeyPredictions(forecast)
	r2, mae, rmse := fitMetrics(actual, fitted)
	forecast.R2Score = r2
	forecast.ModelAccuracy = math.Max(0, r2)
	forecast.MeanAbsoluteError = mae
	forecast.RootMeanSquaredError = rmse
	setGrowingConfidence(forecast, rmse)

	return forecast, nil
}

// generateEnsembleForecast combines multiple models
func (fe *ForecastEngine) generateEnsembleForecast(projectID string, forecastDays int) (*CostForecast, error) {
	// Generate forecasts from all models
	linearForecast, err := fe.generateLinearForecast(projectID, forecastDays)
	if err != nil {
		return nil, err
	}

	exponentialForecast, _ := fe.generateExponentialForecast(projectID, forecastDays)
	movingAvgForecast, _ := fe.generateMovingAverageForecast(projectID, forecastDays)

	// Combine predictions using weighted average (linear=50%, exponential=30%, moving_avg=20%)
	ensemble := &CostForecast{
		Model:          ForecastModelEnsemble,
		GeneratedAt:    fe.now(),
		ForecastDays:   forecastDays,
		BaseCost:       linearForecast.BaseCost,
		BaseDate:       linearForecast.BaseDate,
		HistoricalDays: linearForecast.HistoricalDays,
		DailyForecasts: make(map[int]float64),
	}

	// Weighted average of predictions
	w1, w2, w3 := 0.5, 0.3, 0.2
	for day := 1; day <= forecastDays; day++ {
		prediction := w1 * linearForecast.DailyForecasts[day]
		if exponentialForecast != nil {
			prediction += w2 * exponentialForecast.DailyForecasts[day]
		}
		if movingAvgForecast != nil {
			prediction += w3 * movingAvgForecast.DailyForecasts[day]
		}
		ensemble.DailyForecasts[day] = prediction
	}

	// Set specific time point predictions
	setKeyPredictions(ensemble)

	// Blend accuracy metrics with the same weights, falling back to the
	// linear component's weight when a component is unavailable.
	blend := func(pick func(*CostForecast) float64) float64 {
		total := w1
		val := w1 * pick(linearForecast)
		if exponentialForecast != nil {
			val += w2 * pick(exponentialForecast)
			total += w2
		}
		if movingAvgForecast != nil {
			val += w3 * pick(movingAvgForecast)
			total += w3
		}
		return val / total
	}
	ensemble.ModelAccuracy = blend(func(f *CostForecast) float64 { return f.ModelAccuracy })
	ensemble.MeanAbsoluteError = blend(func(f *CostForecast) float64 { return f.MeanAbsoluteError })
	ensemble.RootMeanSquaredError = blend(func(f *CostForecast) float64 { return f.RootMeanSquaredError })
	ensemble.R2Score = blend(func(f *CostForecast) float64 { return f.R2Score })

	// Derive confidence intervals from the blended RMSE, widening with horizon.
	setGrowingConfidence(ensemble, ensemble.RootMeanSquaredError)

	return ensemble, nil
}

// exhaustionHorizon is the number of days PredictBudgetExhaustion forecasts.
const exhaustionHorizon = 90

// PredictBudgetExhaustion forecasts when the budget left (currentBudget minus
// spentAmount) runs out, with a 90-day linear forecast. BudgetExhaustionDate
// is the first day the forecast spend reaches it; DaysUntilExhaustion is -1
// when no day within the 90 does.
//
// ExhaustionProbability is the probability that the budget has run out by that
// day, or by day 90 when the forecast stays within it (#1367): Φ((spend −
// remaining)/σ), σ being the forecast's standard error for the day (its 95%
// interval's half-width over 1.96). On the exhaustion day the forecast spend
// has reached the budget, so the probability is at least 0.5, and near 0.5
// unless the forecast overshoots by a good part of σ. A budget already spent
// is 1. With two days of history there is no σ: the probability is 0.5 on the
// exhaustion day and 0 otherwise. The probability is approximate: see
// predictionSE in generateLinearForecast.
//
// BudgetExhaustionDate is DaysUntilExhaustion calendar days from now (#1382),
// not that many 24-hour steps, which across a DST change could land on the
// day after or the day before.
func (fe *ForecastEngine) PredictBudgetExhaustion(projectID string, currentBudget, spentAmount float64) (*CostForecast, error) {
	now := fe.now()
	forecast, err := fe.GenerateForecast(projectID, ForecastModelLinear, exhaustionHorizon)
	if err != nil {
		return nil, err
	}

	remainingBudget := currentBudget - spentAmount
	if remainingBudget <= 0 {
		// Budget already exhausted
		exhaustionDate := now
		forecast.BudgetExhaustionDate = &exhaustionDate
		forecast.DaysUntilExhaustion = 0
		forecast.ExhaustionProbability = 1.0
		return forecast, nil
	}

	// Find day when forecast exceeds remaining budget
	for day := 1; day <= exhaustionHorizon; day++ {
		predictedCost := forecast.DailyForecasts[day] - forecast.BaseCost
		if predictedCost >= remainingBudget {
			exhaustionDate := now.AddDate(0, 0, day)
			forecast.BudgetExhaustionDate = &exhaustionDate
			forecast.DaysUntilExhaustion = day

			// #1367: with no σ (two days of history), 0.5, the #1364 fallback:
			// the forecast reaches the budget on this day, and there is no
			// spread to say by how much it is likelier over than under.
			p, ok := forecast.exhaustionProbability(day, remainingBudget)
			if !ok {
				p = 0.5
			}
			forecast.ExhaustionProbability = p
			return forecast, nil
		}
	}

	// The forecast stays within the budget for the whole horizon. #1367: the
	// probability is still that of running out by its last day, not 0; with no
	// σ, the forecast alone says it doesn't: 0.
	forecast.DaysUntilExhaustion = -1 // Indicates > 90 days
	forecast.ExhaustionProbability, _ = forecast.exhaustionProbability(exhaustionHorizon, remainingBudget)
	return forecast, nil
}

// exhaustionProbability is the probability that the spend from now through
// the forecast's day has reached remaining (#1367). The spend is modelled as
// normal, with the forecast spend (DailyForecasts[day] minus BaseCost) as its
// mean and the forecast's standard error for that day as σ, so it is
// Φ((spend − remaining)/σ). That rises with day as the forecast spend does,
// and is 0.5 on the day the forecast spend meets remaining. σ = 0 (history
// lying exactly on the fitted line) is the formula's limit: 1 past the budget,
// 0 short of it, 0.5 on it. ok is false when the forecast has no σ for day.
//
// Spend is cumulative and so never falls: the budget has run out by day if,
// and only if, the spend through day has reached it. The normal model, though,
// is the linear fit's own: it assumes independent errors, which the residuals
// of a cumulative series aren't, so the probability is only as good as that
// interval, which is approximate (predictionSE in generateLinearForecast).
func (f *CostForecast) exhaustionProbability(day int, remaining float64) (p float64, ok bool) {
	sigma, ok := f.stdErr[day]
	if !ok || math.IsNaN(sigma) || math.IsInf(sigma, 0) || sigma < 0 {
		return 0, false
	}
	spend := f.DailyForecasts[day] - f.BaseCost
	if sigma == 0 {
		switch {
		case spend > remaining:
			return 1, true
		case spend < remaining:
			return 0, true
		}
		return 0.5, true
	}
	// Φ(x) = erfc(−x/√2)/2, with x = (spend − remaining)/σ.
	return 0.5 * math.Erfc((remaining-spend)/(sigma*math.Sqrt2)), true
}
