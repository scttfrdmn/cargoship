package manifest

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// TestDependentsOfUnreadable pins #1849's review round 3. A version left out
// of an unreadable manifest's dependents when its chain ran through ANOTHER
// unreadable one (I1): DependentUploads walks the manifests that could be
// read, and stopped there. Whether such a version builds on the first is
// unknown, so it is a possible dependent. The dependents came in listing
// order (N1), not newest first as a delete of them must go.
func TestDependentsOfUnreadable(t *testing.T) {
	at := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	m := func(id, prev string, hour int) *Manifest {
		return &Manifest{UploadID: id, PreviousManifestID: prev, CreatedAt: at.Add(time.Duration(hour) * time.Hour)}
	}
	unreadable := func(ids ...string) []UnreadableManifest {
		u := make([]UnreadableManifest, 0, len(ids))
		for _, id := range ids {
			u = append(u, UnreadableManifest{UploadID: id, Err: errors.New("damaged")})
		}
		return u
	}
	type want struct{ deps, maybe []string }
	for _, tc := range []struct {
		name       string
		unreadable []string
		readable   []*Manifest
		want       map[string]want
	}{
		{
			// Probe 1: v1 damaged, v2 a newer cargoship's, v3 on v2. Probe 2:
			// v1 and v2 damaged, v3 on v2. Both are the same listing here.
			name:       "the reviewer's probes: v3 builds on v2, and v2's manifest can't be read either",
			unreadable: []string{"v1", "v2"}, readable: []*Manifest{m("v3", "v2", 3)},
			want: map[string]want{"v1": {maybe: []string{"v3"}}, "v2": {deps: []string{"v3"}}},
		},
		{
			name: "newest first, though listed oldest first", unreadable: []string{"v1"},
			readable: []*Manifest{m("v2", "v1", 2), m("v3", "v2", 3), m("v4", "v3", 4)},
			want:     map[string]want{"v1": {deps: []string{"v4", "v3", "v2"}}},
		},
		{
			name: "two branches: furthest down a chain first, then the latest created", unreadable: []string{"v1"},
			readable: []*Manifest{m("a2", "v1", 5), m("b2", "v1", 6), m("a3", "a2", 7), m("b3", "b2", 4)},
			want:     map[string]want{"v1": {deps: []string{"a3", "b3", "b2", "a2"}}},
		},
		{
			name: "a chain that reaches an upload that isn't listed runs through none", unreadable: []string{"v1"},
			readable: []*Manifest{m("v3", "gone", 3), m("v2", "v1", 2)},
			want:     map[string]want{"v1": {deps: []string{"v2"}}},
		},
		{
			name: "a chain past a readable version to another unreadable one", unreadable: []string{"v1", "v2"},
			readable: []*Manifest{m("v4", "v3", 4), m("v3", "v2", 3), m("x2", "v1", 2)},
			want: map[string]want{
				"v1": {deps: []string{"x2"}, maybe: []string{"v4", "v3"}},
				"v2": {deps: []string{"v4", "v3"}, maybe: []string{"x2"}},
			},
		},
		{
			name: "a cycle among the readable ones ends the walk", unreadable: []string{"v1"},
			readable: []*Manifest{m("p", "q", 1), m("q", "p", 2)},
			want:     map[string]want{"v1": {}},
		},
		{
			// Round 4: a version's stop is its parent's, walked once.
			name: "a chain into a cycle runs through none, walked from either end", unreadable: []string{"v1"},
			readable: []*Manifest{m("x", "p", 3), m("p", "q", 1), m("q", "p", 2), m("y", "x", 4), m("v2", "v1", 5)},
			want:     map[string]want{"v1": {deps: []string{"v2"}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := unreadable(tc.unreadable...)
			dependentsOfUnreadable(u, tc.readable)
			for _, got := range u {
				w := tc.want[got.UploadID]
				assert.Equal(t, w.deps, got.Dependents, "the dependents of %s", got.UploadID)
				assert.Equal(t, w.maybe, got.MaybeDependents, "the possible dependents of %s", got.UploadID)
				assert.Equal(t, len(w.maybe), got.MaybeDependentCount, "round 4: how many of them")
				// The definite ones are DependentUploads', in another order.
				assert.ElementsMatch(t, DependentUploads(got.UploadID, tc.readable), got.Dependents)
			}
		})
	}
}
