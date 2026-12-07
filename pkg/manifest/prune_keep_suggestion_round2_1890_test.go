package manifest

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// keepLastOf plans keep-last n of vs, fetching each version with fetch, or
// from vs when fetch is nil.
func keepLastOf(vs []*Manifest, n int, fetch ChainFetcher) (*PrunePlan, error) {
	if fetch == nil {
		byID := map[string]*Manifest{}
		for _, v := range vs {
			byID[v.UploadID] = v
		}
		fetch = chainFetch(byID)
	}
	return PlanKeepLast(context.Background(), vs, n, fetch)
}

// TestPlanKeepLast_TheRefusalNamesOnlyAKeepLastThatPlans pins #1890's
// review round 2. The refusal named the --keep-last that keeps the mixed
// chain's full version whenever it pruned something, but that value can be
// refused itself: a1 (direct) → a3 (chunked) and b2 (direct) → b4
// (chunked). Keeping the newest one compacts b4 with b2; keeping through b2
// compacts a3 with a1. A value is named only when it plans.
func TestPlanKeepLast_TheRefusalNamesOnlyAKeepLastThatPlans(t *testing.T) {
	vs := []*Manifest{modeVersion("a1", 1, "", "d1", false), modeVersion("b2", 2, "", "d2", false),
		modeVersion("a3", 3, "a1", "k3", true), modeVersion("b4", 4, "b2", "k4", true)}
	_, err := keepLastOf(vs, 1, nil)
	require.Error(t, err)
	assert.ErrorContains(t, err, "prune would compact version 4 (upload b4)")
	_, err3 := keepLastOf(vs, 3, nil)
	require.Error(t, err3, "keeping through b2 compacts a3 with a1")
	assert.NotContains(t, err.Error(), "--keep-last 3", "a value that is refused itself")
	assert.ErrorContains(t, err, "upload a full version (sync --force) and prune to it")
}

// TestPlanKeepLast_AChainThatCantBeReadDoesntHideTheRefusal (#1890 review
// round 2): looking for a smaller --keep-last to name, a value whose chains
// can't be resolved is skipped. The error of resolving it was returned in
// place of the refusal.
func TestPlanKeepLast_AChainThatCantBeReadDoesntHideTheRefusal(t *testing.T) {
	vs := []*Manifest{modeVersion("u1", 1, "", "d1", false), modeVersion("u2", 2, "u1", "k2", true),
		modeVersion("u3", 3, "u2", "k3", true), modeVersion("u4", 4, "u3", "k4", true)}
	byID := map[string]*Manifest{}
	for _, v := range vs {
		byID[v.UploadID] = v
	}
	stored := chainFetch(byID)
	fetch := func(ctx context.Context, id string) (*Manifest, error) {
		if id == "u2" {
			return nil, errors.New("cargoship-test 1890: u2 can't be read")
		}
		return stored(ctx, id)
	}
	_, err := keepLastOf(vs, 3, fetch)
	require.Error(t, err)
	assert.ErrorContains(t, err, "prune would compact version 2 (upload u2)")
	assert.NotContains(t, err.Error(), "can't be read")
	assert.NotContains(t, err.Error(), "keeps fewer")
}

// TestPlanKeepLast_TheRefusalCanNameKeepLastOne (#1890 review round 2, M6):
// the largest smaller value that compacts no mixed chain may be 1.
func TestPlanKeepLast_TheRefusalCanNameKeepLastOne(t *testing.T) {
	vs := []*Manifest{modeVersion("u1", 1, "", "d1", false), modeVersion("u2", 2, "u1", "k2", true),
		modeVersion("u3", 3, "", "k3", true)}
	_, err := keepLastOf(vs, 2, nil)
	require.Error(t, err)
	assert.ErrorContains(t, err, "--keep-last 1 keeps fewer versions")
	plan, err := keepLastOf(vs, 1, nil)
	require.NoError(t, err)
	assert.NotEmpty(t, plan.Prune)
}

// TestPlanKeepLast_EveryCompactionIsChecked (#1890 review round 2, M8): of
// the two kept versions a prune compacts, b4's chain has one mode and a3's
// mixes them, so the prune is refused though the first it checks is fine.
func TestPlanKeepLast_EveryCompactionIsChecked(t *testing.T) {
	vs := []*Manifest{modeVersion("a1", 1, "", "d1", false), modeVersion("b2", 2, "", "k2", true),
		modeVersion("a3", 3, "a1", "k3", true), modeVersion("b4", 4, "b2", "k4", true)}
	_, err := keepLastOf(vs, 2, nil)
	require.Error(t, err)
	assert.ErrorContains(t, err, "prune would compact version 3 (upload a3)")
}
