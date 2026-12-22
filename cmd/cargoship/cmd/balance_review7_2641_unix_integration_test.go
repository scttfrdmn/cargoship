//go:build integration && unix

package cmd

import (
	"context"
	"net/http"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBalanceDryRun_ASignalAsItChecksTheChunksKeysStops pins the #2641
// review, round 7, 2: a dry run wrapped every error of its checks of the
// chunks' keys as what --execute would refuse, and caught no signal. Ctrl-C
// as it read the bucket's default encryption ended it with no word, or,
// on a cancelled context, said --execute would be REFUSED for "context
// canceled", exit 1. It is the run's interruption now, as for --execute
// (TestBalanceExecute_ASignalAsItChecksTheChunksKeysStops): exit 130.
func TestBalanceDryRun_ASignalAsItChecksTheChunksKeysStops(t *testing.T) {
	e := newUploadEmulator(t)
	key := e.newKey(t)
	e.defaultKMS2641(t, key)
	const prefix = "balance2641drysignal"
	m := e.chunked2641(t, prefix, 12, 2048)
	require.Nil(t, m.Encryption, "the test needs an upload whose manifest records no key, which #903 balances")
	before, etag := e.keys(t, prefix), e.manifestETag(t, prefix, m.UploadID)

	held := make(chan struct{}, 1)
	read := &raceStep{match: isBucketEncryptionRead, serve: func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		held <- struct{}{}
		select {
		case <-r.Context().Done(): // the signal stopped the read
		case <-time.After(20 * time.Second):
			next.ServeHTTP(w, r)
		}
	}}
	raceProxy(t, read)

	out, err := signalBalance(t, syscall.SIGINT, held, func() (string, error) {
		return e.balance(t, prefix, m.UploadID, nil, "--dry-run", "--threshold", "1.01")
	})
	read.off.Store(true)
	t.Log(out)
	require.Error(t, err, out)
	assert.Equal(t, ExitInterrupted, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "balance of "+m.UploadID+" interrupted by SIGINT before it wrote anything, so "+
		"the upload is as it was")
	assert.ErrorIs(t, err, context.Canceled, "its cause is the cancelled read")
	assert.NotContains(t, out, "would be REFUSED", "a signal is no refusal")
	assert.NotContains(t, out, "failed on its own", "the signal stopped it")
	assert.Equal(t, etag, e.manifestETag(t, prefix, m.UploadID), "the manifest is as it was")
	assert.Equal(t, before, e.keys(t, prefix), "nothing written")
}
