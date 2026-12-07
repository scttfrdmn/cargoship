package manifest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPlanKeepLast_TheRefusalNamesAKeepLastThatPrunes pins #1831 (#1819
// item 1). A refusal to compact a chain that mixes modes named the
// --keep-last that keeps the chain's full version. When that version is the
// oldest, the value kept every version, so it pruned nothing. It is named
// only when it prunes something, beside the largest smaller value that
// compacts no such chain, if there is one.
func TestPlanKeepLast_TheRefusalNamesAKeepLastThatPrunes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		versions []*Manifest
		n        int
		want     []string
		not      []string
		works    int // a --keep-last the refusal names, which plans; 0: none
	}{
		{name: "the full version is the oldest; a smaller value works",
			versions: []*Manifest{modeVersion("u1", 1, "", "d1", false), modeVersion("u2", 2, "u1", "k2", true),
				modeVersion("u3", 3, "", "k3", true), modeVersion("u4", 4, "u3", "d4", false)},
			n: 3, want: []string{"--keep-last 2 keeps fewer versions"}, not: []string{"--keep-last 4"}, works: 2},
		{name: "the full version prunes something; no smaller value works",
			versions: []*Manifest{modeVersion("u1", 1, "", "d1", false), modeVersion("u2", 2, "", "d2", false),
				modeVersion("u3", 3, "u2", "k3", true), modeVersion("u4", 4, "u3", "k4", true)},
			n: 2, want: []string{"--keep-last 3 keeps version 2"}, not: []string{"keeps fewer"}, works: 3},
		{name: "neither",
			versions: []*Manifest{modeVersion("u1", 1, "", "d1", false), modeVersion("u2", 2, "u1", "k2", true),
				modeVersion("u3", 3, "u2", "k3", true)},
			n: 2, want: []string{"upload a full version (sync --force) and prune to it"}, not: []string{"--keep-last"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			byID := map[string]*Manifest{}
			for _, v := range tc.versions {
				byID[v.UploadID] = v
			}
			fetch := chainFetch(byID)
			_, err := PlanKeepLast(context.Background(), tc.versions, tc.n, fetch)
			require.Error(t, err)
			for _, w := range tc.want {
				assert.ErrorContains(t, err, w)
			}
			for _, n := range tc.not {
				assert.NotContains(t, err.Error(), n)
			}
			if tc.works > 0 {
				plan, err := PlanKeepLast(context.Background(), tc.versions, tc.works, fetch)
				require.NoError(t, err, "the --keep-last %d the refusal names", tc.works)
				assert.NotEmpty(t, plan.Prune, "and it prunes something")
			}
		})
	}
}
