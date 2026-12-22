package cmd

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type costRecordKey struct{}

// TestCostRecordContexts pins the #2754 review's round 2: a cost record's
// store context keeps the caller's values but not its cancellation, so a
// signal that cancels the run's context doesn't lose the record, and is
// bounded; its price context ends with the caller's, so the signal cuts the
// live prices short, and is bounded sooner.
func TestCostRecordContexts(t *testing.T) {
	parent, cancel := context.WithCancel(context.WithValue(context.Background(), costRecordKey{}, "v"))
	start := time.Now()
	store, price, done := costRecordContexts(parent)
	defer done()

	for name, ctx := range map[string]context.Context{"store": store, "price": price} {
		assert.Equal(t, "v", ctx.Value(costRecordKey{}), "%s keeps the caller's values", name)
	}
	sd, ok := store.Deadline()
	require.True(t, ok, "the store is bounded")
	assert.WithinDuration(t, start.Add(costRecordBound), sd, time.Second)
	pd, ok := price.Deadline()
	require.True(t, ok, "the live prices are bounded")
	assert.WithinDuration(t, start.Add(costPricingBound), pd, time.Second)
	assert.True(t, pd.Before(sd), "the prices end before the store's bound")

	cancel() // the signal the run's handler holds
	select {
	case <-price.Done():
	case <-time.After(time.Second):
		t.Fatal("the caller's cancellation didn't end the live prices")
	}
	assert.NoError(t, store.Err(), "the caller's cancellation ended the store's context, which loses the record")

	done()
	assert.Error(t, store.Err(), "done ends the store's context")
}
