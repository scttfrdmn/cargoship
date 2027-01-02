//go:build integration

package cmd

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hookTransport sends each request of the client it is the transport of to
// the emulator, calling before first, and after once it is answered, when
// they are set.
type hookTransport struct {
	before func(*http.Request)
	after  func(*http.Request, *http.Response)
}

func (h *hookTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if h.before != nil {
		h.before(r)
	}
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err == nil && h.after != nil {
		h.after(r, resp)
	}
	return resp, err
}

// balanceSettings sets, for t, the flags balance --execute runs with, as
// rebalanceRead does, so a balance can run beside a prune without either
// setting them.
func balanceSettings(t *testing.T) {
	t.Helper()
	threshold, yes, tag := balanceThreshold, balanceYes, balanceTagChunks
	t.Cleanup(func() { balanceThreshold, balanceYes, balanceTagChunks = threshold, yes, tag })
	balanceThreshold, balanceYes, balanceTagChunks = 2.0, true, false
}

// balanceVia runs balance --execute on the upload at prefix and id, as
// balanceNow does, with rt the transport of its every request, and returns
// what it printed and its error. Its requests go straight to the emulator,
// not through raceProxy, which a prune beside it goes through.
func (e *uploadEmulator) balanceVia(prefix, id string, rt http.RoundTripper) (string, error) {
	ctx := context.Background()
	client := s3.New(e.s3.Options(), func(o *s3.Options) { o.HTTPClient = &http.Client{Transport: rt} })
	m, src, err := readBalanceManifest(ctx, client, e.kms, e.bucket, prefix, id)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	c := &cobra.Command{}
	c.SetIn(strings.NewReader(""))
	c.SetOut(&out)
	c.SetErr(&out)
	err = runRebalancing(ctx, c, m, src, client, e.kms, e.bucket, prefix, id, false, nil, nil)
	return out.String(), err
}

// TestPrune_ABackupRemovedBetweenItsHeadAndItsGetIsNone pins the #1858
// review round 5's N1: a backup that a prune's HEAD found and that was
// removed before its GET, as the undo of a compaction removes its backup,
// failed the prune with GetObject's 404. It is none, as a HEAD's 404 is;
// the check before any delete finds the kept versions' manifests as they
// are then.
func TestPrune_ABackupRemovedBetweenItsHeadAndItsGetIsNone(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "backup-gone-before-get"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	original, err := e.manifestOf(t, prefix, kept).ToJSONCompressed()
	require.NoError(t, err)
	e.compactAndStop(t, prefix, dataset, kept)
	bak := e.putBackup(t, prefix, kept, original, "", nil)
	gone := &raceStep{match: func(r *http.Request) bool { return r.Method == http.MethodGet && isBackupRead(kept)(r) },
		run: func(*http.Request) {
			_, err := e.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(bak)})
			require.NoError(t, err)
		}}
	raceProxy(t, gone)

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.True(t, gone.fired.Load(), "the prune read the backup")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Pruned 1 version(s)")
	assert.NotContains(t, anyVersionsUnder(t, e, prefix), pruned)
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}
