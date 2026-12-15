package cmd

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// checkPin is the pin of dir for watch path watch, as a cycle's check takes
// it (holdRoot), with the root closed again, for a test of the checks
// alone: Windows refuses to rename a directory above one a handle is open
// in.
func checkPin(t *testing.T, watch, dir string) *rootPin {
	t.Helper()
	pin, root := holdRoot(watch, dir)
	require.NoError(t, root.Close())
	return pin
}

// heldCycle is p as a ghostship cycle of watch path watch runs it: holding
// its sourcePath open, pinned to it (holdingRoot), as followRoot gives it,
// with the root closed when the test ends. around, when set, wraps the
// cycle's check of its path: it is called with the stage and the check.
func heldCycle(t *testing.T, p syncRunParams, watch string, around func(stage string, check func(string) error) error) syncRunParams {
	t.Helper()
	p = p.holdingRoot(watch)
	t.Cleanup(func() { assert.NoError(t, p.root.Close()) })
	if around != nil {
		check := p.rootCheck
		p.rootCheck = func(stage string) error { return around(stage, check) }
	}
	return p
}

// dryCycle is a ghostship cycle of docs that reads nothing from S3 (a dry
// run, with force), whose client refuses every request and counts them in
// sent.
func dryCycle(docs string, sent *atomic.Int32) syncRunParams {
	client := s3.New(s3.Options{Region: "us-east-1", Credentials: aws.AnonymousCredentials{},
		HTTPClient: refusingHTTP{sent: sent}, RetryMaxAttempts: 1})
	return syncRunParams{s3Client: client, bucket: "b", prefix: "p", sourcePath: docs, force: true, dryRun: true}
}

// deltaSizes is the size of each file a cycle's delta records new, by path.
func deltaSizes(t *testing.T, res *syncRunResult) map[string]int64 {
	t.Helper()
	require.NotNil(t, res)
	require.NotNil(t, res.Delta)
	got := map[string]int64{}
	for _, f := range res.Delta.New {
		got[f.Path] = f.Size
	}
	return got
}

// TestHoldRoot pins #2273's review, I1: a cycle's pin is the identity of
// the handle it reads its watch path through, read from that handle as it
// is opened, so there is no time between the pin and the open. The pin was
// a stat of the path, and the handle opened later, by the path, with a
// check of one against the other that no test ran through a cycle. A link
// in place as the handle is opened, taken away again, is caught at the next
// check of the path.
func TestHoldRoot(t *testing.T) {
	t.Run("the directory", func(t *testing.T) {
		_, docs := handleTree2273(t)
		pin, root := holdRoot(docs, docs)
		t.Cleanup(func() { assert.NoError(t, root.Close()) })
		require.True(t, root.Held())
		now, err := os.Stat(docs)
		require.NoError(t, err)
		assert.True(t, os.SameFile(pin.id, now), "the pin is of the directory at the path")
		assert.NoError(t, pin.check(rootBeforeScan))
	})
	t.Run("a directory above the watch path as it is opened", func(t *testing.T) {
		base, docs := handleTree2273(t)
		sw := newLinkSwap2273(t, base, "share", "other")
		t.Cleanup(sw.undo)
		sw.swap()
		pin, root := holdRoot(docs, docs)
		held, err := root.Stat()
		require.NoError(t, err)
		require.NoError(t, root.Close()) // so Windows lets the swap be undone
		other, err := os.Stat(filepath.Join(base, "other", "docs"))
		require.NoError(t, err)
		assert.True(t, os.SameFile(held, other), "the open followed the link")
		assert.True(t, os.SameFile(pin.id, held), "and the pin is of what it opened")
		sw.undo()
		err = pin.check(rootBeforeScan)
		require.Error(t, err, "the path names another directory than the cycle holds")
		assert.Contains(t, err.Error(), "watch path "+docs+" is another directory than the one this cycle checked")
	})
	t.Run("the watch path itself as it is opened", func(t *testing.T) {
		base, docs := handleTree2273(t)
		sw := newLinkSwap2273(t, base, filepath.Join("share", "docs"), filepath.Join("other", "docs"))
		t.Cleanup(sw.undo)
		sw.swap()
		pin, root := holdRoot(docs, docs)
		t.Cleanup(func() { assert.NoError(t, root.Close()) })
		assert.False(t, root.Held(), "a link isn't opened")
		assert.Nil(t, pin.id)
		sw.undo()
		err := pin.check(rootBeforeScan)
		require.Error(t, err, "the cycle holds nothing it could read")
		assert.Contains(t, err.Error(), "watch path "+docs+" was a symbolic link when this cycle opened it")
	})
	t.Run("missing", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "missing")
		pin, root := holdRoot(missing, missing)
		t.Cleanup(func() { assert.NoError(t, root.Close()) })
		assert.False(t, root.Held())
		assert.Nil(t, pin.id, "nothing is read through it: the scan names it (#705)")
		assert.NoError(t, pin.check(rootBeforeScan))
	})
}

// TestCycle_ASwapAfterThePinChangesNothingItReads pins #2273's review, I1,
// through a cycle: a link swapped in after the cycle's check of its watch
// path pinned it, and taken away again just before the check before the
// scan, which then passes. The cycle reads the directory the pin holds, so
// the delta holds the watch path's files. Before, the cycle opened the path
// again as it started, and only a check of that handle against the pin,
// which nothing tested, kept it from reading the other tree: dropped, the
// delta held that tree's files under the watch path's name.
func TestCycle_ASwapAfterThePinChangesNothingItReads(t *testing.T) {
	for _, tc := range swaps2273 {
		t.Run(tc.name, func(t *testing.T) {
			base, docs := handleTree2273(t)
			sw := newLinkSwap2273(t, base, tc.rel, tc.other)
			t.Cleanup(sw.undo)
			var sent atomic.Int32
			p := heldCycle(t, dryCycle(docs, &sent), docs, func(stage string, check func(string) error) error {
				if stage == rootBeforeScan {
					sw.undo() // gone again before the check, which then passes
				}
				return check(stage)
			})
			sw.swap() // after the pin, before the cycle starts
			if sw.refusals > 0 {
				t.Skip("the OS refused the swap of a directory above one the cycle holds, so there is none to read")
			}
			res, err := runOneSync(context.Background(), p)
			require.NoError(t, err)
			assert.Equal(t, map[string]int64{"mine.txt": int64(len(mine2273))}, deltaSizes(t, res),
				"the cycle reads the watch path's files, and none outside it")
			assert.Zero(t, sent.Load(), "nothing may be sent to S3")
		})
	}
}

// TestRunOneSync_ACheckWithNoHeldRootIsRefused pins #2273's review: a cycle
// that checks its watch path reads only through the handle its pin is of,
// so one given a check and no handle stops before it reads anything rather
// than open the path again.
func TestRunOneSync_ACheckWithNoHeldRootIsRefused(t *testing.T) {
	_, docs := handleTree2273(t)
	var sent atomic.Int32
	p := dryCycle(docs, &sent)
	p.rootCheck = func(string) error { return nil }
	res, err := runOneSync(context.Background(), p)
	require.Error(t, err)
	assert.Nil(t, res)
	assert.Contains(t, err.Error(), "refusing to run the cycle of "+docs+": it checks the directory")
	assert.Zero(t, sent.Load())
}

// TestRunOneSync_AWatchPathItCantListIsNamedUnreadable pins #2273's
// review, I3: a watch directory the agent can stat but not list, as a share
// its user may not read, is named as unreadable, as #705 names it. The pin
// was a stat of the path, which needs no read access, and the open failed,
// so the cycle was refused as one whose watch path was replaced, and sent
// the operator to find who changed the directories above it, every cycle.
func TestRunOneSync_AWatchPathItCantListIsNamedUnreadable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a mode of 000 doesn't take read access away on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads a directory of mode 000")
	}
	_, docs := handleTree2273(t)
	require.NoError(t, os.Chmod(docs, 0))
	t.Cleanup(func() { assert.NoError(t, os.Chmod(docs, 0o750)) })
	var sent atomic.Int32
	res, err := runOneSync(context.Background(), heldCycle(t, dryCycle(docs, &sent), docs, nil))
	require.Error(t, err)
	assert.Nil(t, res)
	assert.Contains(t, err.Error(), "cannot read source directory "+docs, "#705's message")
	assert.Contains(t, err.Error(), "permission denied")
	assert.NotContains(t, err.Error(), "#2206", "not refused as replaced")
	assert.Zero(t, sent.Load())
}
