package cmd

import (
	"errors"
	"fmt"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestUnreadableManifestsWay_IsBounded pins #1849's review round 4 (N1) for
// the refusal's text. Each unreadable manifest's "may also give up" list
// held every other one, O(unreadable²), though the text names at most
// manifest.MaxNamedSkipped of them, then a count, and five ways.
func TestUnreadableManifestsWay_IsBounded(t *testing.T) {
	const n = 3000
	u := &manifest.UnreadableManifestsError{Bucket: "fleet-bucket", ListPrefix: "writers/w1/uploads/"}
	for i := range n {
		m := manifest.UnreadableManifest{UploadID: fmt.Sprintf("u%05d", i), Err: errors.New("cargoship-test 1849 r4"),
			Dependents: []string{fmt.Sprintf("r%05d", i)}}
		for j := range manifest.MaxNamedSkipped {
			m.MaybeDependents = append(m.MaybeDependents, fmt.Sprintf("r%05d-%d", i, j))
		}
		u.Manifests = append(u.Manifests, m)
	}
	var way string
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	way = unreadableManifestsWay(u, "sync to this prefix")
	runtime.ReadMemStats(&after)
	assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(32<<20), "bytes allocated for %d unreadable manifests", n)

	assert.Contains(t, way, "removing upload u00000's gives up upload r00000; removing upload u00001's gives up "+
		"upload r00001;")
	assert.Contains(t, way, "and 2995 more. The next sync to this prefix", "five ways, then a count")
	// The other 2999 that can't be read, then its own 20: 20 named.
	assert.Contains(t, way, "removing upload u00000's may also give up uploads u00001, u00002, ")
	assert.Contains(t, way, "u00020 and 2999 more; removing upload u00001's may also give up uploads u00000, u00002")
	assert.Contains(t, way, "and 2995 more. Delete refuses on the same grounds")

	// Round 4: what dependentsOfUnreadable names is a count's first ones.
	u.Manifests[0].MaybeDependentCount = 500
	way = unreadableManifestsWay(u, "sync to this prefix")
	assert.Contains(t, way, "u00020 and 3479 more; removing upload u00001's", "2999 that can't be read, and 500")
}

// TestWaysNamed: the first five ways are built, and the rest counted.
func TestWaysNamed(t *testing.T) {
	var w waysNamed
	assert.Empty(t, w.String())
	built := 0
	for i := range 7 {
		w.add(func() string { built++; return fmt.Sprintf("way %d", i) })
	}
	assert.Equal(t, "way 0; way 1; way 2; way 3; way 4; and 2 more", w.String())
	assert.Equal(t, 5, built, "only the ways named are built")
	assert.Equal(t, "a, b and 3 more", namedListOf([]string{"a", "b"}, 5))
	assert.Equal(t, "a, b", namedListOf([]string{"a", "b"}, 2))
}
