package manifest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestKeepLastOf_APinnedTargetIsPrunedByNone pins #2802's KeepLastOf part.
// A prune keeps the versions a compaction's backup pins, so none prunes a
// pinned target, while a pin of another version, which the --keep-last
// keeps anyway, changes nothing.
func TestKeepLastOf_APinnedTargetIsPrunedByNone(t *testing.T) {
	v1, v2, v3, fetch := buildChain3()
	all := []*Manifest{v1, v2, v3}
	ctx := context.Background()
	assert.Equal(t, 2, KeepLastOf(ctx, all, v1, fetch))
	assert.Zero(t, KeepLastOf(ctx, all, v1, fetch, "u1"))
	assert.Equal(t, 2, KeepLastOf(ctx, all, v1, fetch, "u2"))
}

// TestKeptByKeepLast pins the split #2802's prune reads the backups of:
// the newest n, as PlanKeepLast counts them, and the others.
func TestKeptByKeepLast(t *testing.T) {
	v1, v2, v3, _ := buildChain3()
	all := []*Manifest{v2, v1, v3}
	for _, c := range []struct {
		n          int
		kept, rest []string
	}{
		{0, nil, []string{"u3", "u2", "u1"}},
		{1, []string{"u3"}, []string{"u2", "u1"}},
		{2, []string{"u3", "u2"}, []string{"u1"}},
		{3, []string{"u3", "u2", "u1"}, nil},
		{9, []string{"u3", "u2", "u1"}, nil},
	} {
		kept, rest := KeptByKeepLast(all, c.n)
		assert.Equal(t, c.kept, idsOrNil(kept), "kept by --keep-last %d", c.n)
		assert.Equal(t, c.rest, idsOrNil(rest), "the rest of --keep-last %d", c.n)
		if c.n >= 1 && c.n < len(all) {
			plan, err := PlanKeepLast(context.Background(), all, c.n, chainFetch(map[string]*Manifest{"u1": v1, "u2": v2, "u3": v3}))
			if assert.NoError(t, err) {
				assert.Equal(t, ids(plan.Keep), ids(kept), "as PlanKeepLast keeps them")
			}
		}
	}
}

// idsOrNil is ids, nil for none.
func idsOrNil(ms []*Manifest) []string {
	if len(ms) == 0 {
		return nil
	}
	return ids(ms)
}
