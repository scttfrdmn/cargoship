//go:build integration

package cmd

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRunOneSync_AVersionAnExpiryFoundRewrittenKeepsItsTime pins #1901 item
// 4 (#1847 review round 3, mutant S6). The record of a version that the
// re-validation of an expired entry found rewritten, as listed, and that
// isn't the version the cycle builds on, keeps the newest time S3 listed
// under its uploads/<id>/, as the parent's does. Without it, a balance
// before the record counts as one since it (balancedSince), and hides a
// later loss of the version's objects once a prune removes its manifest.
func TestRunOneSync_AVersionAnExpiryFoundRewrittenKeepsItsTime(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	// v2 builds on v1; a balance of v1 vacates its chunk; the entry expires.
	p, _, v1 := balancedExpiredWriter(t, e, true)
	res := requireCacheCycle(t, p)
	t.Logf("parent warning: %s", res.ParentWarning)
	require.Equal(t, []string{v1}, rewritesOf(t, p), "the expiry found v1, under the version it builds on, rewritten")
	require.NotEqual(t, v1, entryChain(t, p)[0], "v1 isn't the version the cycle builds on")

	_, modified, err := uploadRootListing(ctx, e.s3, e.bucket, p.prefix, v1)
	require.NoError(t, err)
	var newest time.Time
	for _, at := range modified {
		if at.After(newest) {
			newest = at
		}
	}
	require.False(t, newest.IsZero())
	rs, err := p.manifestCache.LoadRewrites(cacheKeyFor(p))
	require.NoError(t, err)
	require.Len(t, rs, 1)
	assert.True(t, rs[0].Listed.Equal(newest), "the record keeps the newest time S3 listed under v1's root: %v, want %v",
		rs[0].Listed, newest)
}
