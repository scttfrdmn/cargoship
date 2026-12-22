package cmd

import (
	"bytes"
	"context"
	"syscall"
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

// TestGateContext pins the #2754 review's round 3, 1: the context a budget
// gate's manager is loaded under keeps the command's values, and its
// cancellation until the cost record starts; from then on the command's
// cancellation doesn't reach it, and costRecordBound ends it.
func TestGateContext(t *testing.T) {
	prev := costRecordBound
	costRecordBound = 100 * time.Millisecond
	t.Cleanup(func() { costRecordBound = prev })

	t.Run("before the record", func(t *testing.T) {
		parent, cancel := context.WithCancel(context.WithValue(context.Background(), costRecordKey{}, "v"))
		g := newGateContext(parent)
		defer g.stop()
		assert.Equal(t, "v", g.ctx.Value(costRecordKey{}), "it keeps the command's values")
		cancel()
		select {
		case <-g.ctx.Done():
		case <-time.After(time.Second):
			t.Fatal("the command's cancellation before the record didn't reach the gate's context")
		}
	})
	t.Run("in the record", func(t *testing.T) {
		parent, cancel := context.WithCancel(context.Background())
		defer cancel()
		g := newGateContext(parent)
		defer g.stop()
		time.Sleep(2 * costRecordBound)
		require.NoError(t, g.ctx.Err(), "the bound started before the record")
		start := time.Now()
		g.record()
		g.record() // once
		cancel()
		assert.NoError(t, g.ctx.Err(), "the command's cancellation in the record reached the gate's context")
		select {
		case <-g.ctx.Done():
			assert.GreaterOrEqual(t, time.Since(start), costRecordBound, "the bound ended it early")
		case <-time.After(time.Second):
			t.Fatal("costRecordBound didn't end the gate's context")
		}
	})
	t.Run("stop", func(t *testing.T) {
		g := newGateContext(context.Background())
		g.stop()
		assert.Error(t, g.ctx.Err(), "stop ends the gate's context")
	})
	var none *gateContext
	none.record() // a record with no gate's manager
}

// TestWarnStoppedAfterRecord pins the #2754 review's round 3, 2: the warning
// of a signal that stopped a run once its upload completed says what the
// cost record came to. It said the cost is recorded whatever that was.
func TestWarnStoppedAfterRecord(t *testing.T) {
	for _, tc := range []struct {
		recorded costOutcome
		skipped  []string
		want     string
	}{
		{costRecorded, nil, "⚠️  SIGTERM arrived after upload u completed; the upload is complete, and its cost is " +
			"recorded. The run stopped there\n"},
		{costUntracked, nil, "⚠️  SIGTERM arrived after upload u completed; the upload is complete, and no budget " +
			"tracks its cost: it names no project, and there is no budget store. The run stopped there\n"},
		{costFailed, []string{"its .dvc files (--generate-dvc-files)"}, "⚠️  SIGTERM arrived after upload u completed; " +
			"the upload is complete, but its cost isn't recorded, as the warning above says. The run stopped there, " +
			"without:\n   • its .dvc files (--generate-dvc-files)\n"},
	} {
		var buf bytes.Buffer
		warnStoppedAfterRecord(&buf, syscall.SIGTERM, "u", tc.recorded, tc.skipped)
		assert.Equal(t, tc.want, buf.String())
	}
}
