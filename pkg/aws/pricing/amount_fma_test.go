package pricing

import "testing"

// TestRate_CostOfAnUnchangedPriceSavesNothing: a price no contract changed
// costs the same at list and net, so its savings are exactly 0. On arm64 the
// compiler fused a product into NewAmount's subtraction (an FMA), leaving a
// tiny nonzero saving, and the text output then showed "savings $-0.0000"
// for a user with no contract pricing at all (#1391).
func TestRate_CostOfAnUnchangedPriceSavesNothing(t *testing.T) {
	for _, price := range []float64{0.09, 0.023, 0.0125, 0.00099, 0.0036, 0.005, 0.0004} {
		for _, q := range []float64{10, 100, 1024, 1.7, 0.3, 2300000.0 / (1024 * 1024 * 1024), 12345.678} {
			r := Rate{List: price, Net: price}
			if a := r.Cost(q); a.Savings != 0 || a.ListCost != a.NetCost {
				t.Errorf("%v x %v: %+v, want no savings", q, price, a)
			}
			if a := r.Cost(q).Times(12); a.Savings != 0 {
				t.Errorf("%v x %v x 12: %+v, want no savings", q, price, a)
			}
		}
	}
}
