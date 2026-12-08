package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLateSignalWarning pins the #2002 review's L2. The warning of a signal
// that reached a balance once its updated manifest was stored said "this run
// finished what followed first" also when what followed returned an error,
// or its grace ran out before it finished. It says so only when the run
// returned no error and its grace context is live. #2038: and as a sentence,
// "the balance stands, and this run …"; it read "stands; and this run …".
func TestLateSignalWarning(t *testing.T) {
	live := context.Background()
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	const stands = "⚠️  SIGINT arrived after the updated manifest of u1 was stored; the balance stands; "
	for _, tc := range []struct {
		name  string
		err   error
		grace context.Context
		want  string
	}{
		{"what followed ran to its end", nil, live,
			"⚠️  SIGINT arrived after the updated manifest of u1 was stored; the balance stands, and this run finished " +
				"what followed first"},
		{"what followed failed", errors.New("a pre-#1012 manifest could not be removed"), live,
			stands + "see above for what followed"},
		{"the grace ran out", nil, gone, stands + "see above for what followed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, lateSignalWarning(syscall.SIGINT, "u1", tc.err, tc.grace))
		})
	}
}

// TestUnlessStopped_ADoneContextAsksNothing pins the #2002 review's nit: a
// signal that stopped the run before the question started its goroutine
// still started it, to ask what nobody answers. The question isn't asked.
func TestUnlessStopped_ADoneContextAsksNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out bytes.Buffer
	asked := make(chan struct{}, 1)
	err := unlessStopped(ctx, &out, func(w io.Writer) error {
		asked <- struct{}{}
		_, _ = io.WriteString(w, "Proceed with the rebalance? [y/N]: ")
		return nil
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.ErrorContains(t, err, "stopped at the question, before anything was written")
	select {
	case <-asked:
		t.Fatal("the question was asked of a run already stopped")
	case <-time.After(100 * time.Millisecond):
	}
	assert.Empty(t, out.String())
}
