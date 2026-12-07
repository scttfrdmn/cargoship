package manifest

import (
	"errors"
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// allocatedBy is how many bytes f allocates.
func allocatedBy(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// TestDependentsOfUnreadable_IsBounded pins #1849's review round 4 (N1).
// Every unreadable manifest held every other chain's stop as a possible
// dependent, O(unreadable × readable): at 10000 of each, 5.8 s and 10.7 GiB,
// so a NAS container was OOM-killed instead of printing the refusal, which a
// disabled KMS key makes likely. And each readable manifest's chain was
// walked back on its own, O(readable × chain length). The possible
// dependents are now capped at MaxNamedSkipped, with a count, and each
// chain is walked once.
func TestDependentsOfUnreadable_IsBounded(t *testing.T) {
	const n = 3000
	const limit = 32 << 20
	at := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	t.Run("many chains, each on its own unreadable manifest", func(t *testing.T) {
		unreadable := make([]UnreadableManifest, n)
		readable := make([]*Manifest, n)
		for i := range n {
			unreadable[i] = UnreadableManifest{UploadID: fmt.Sprintf("u%05d", i), Err: errors.New("cargoship-test 1849 r4")}
			readable[i] = &Manifest{UploadID: fmt.Sprintf("r%05d", i), PreviousManifestID: fmt.Sprintf("u%05d", i),
				CreatedAt: at.Add(time.Duration(i) * time.Second)}
		}
		got := allocatedBy(func() { dependentsOfUnreadable(unreadable, readable) })
		assert.Less(t, got, uint64(limit), "bytes allocated for %d unreadable and %d readable manifests", n, n)
		for _, u := range unreadable {
			require.Len(t, u.Dependents, 1, u.UploadID)
			require.LessOrEqual(t, len(u.MaybeDependents), MaxNamedSkipped, u.UploadID)
			assert.Equal(t, n-1, u.MaybeDependentCount, "every other chain's version, counted: %s", u.UploadID)
		}
		named := func(from, to int) []string { // r<from> down to r<to>
			var ids []string
			for i := from; i >= to; i-- {
				ids = append(ids, fmt.Sprintf("r%05d", i))
			}
			return ids
		}
		assert.Equal(t, named(n-1, n-MaxNamedSkipped), unreadable[0].MaybeDependents, "the latest created first")
		assert.Equal(t, named(n-2, n-MaxNamedSkipped-1), unreadable[n-1].MaybeDependents, "its own left out")
	})
	t.Run("one long chain on an unreadable manifest", func(t *testing.T) {
		unreadable := []UnreadableManifest{{UploadID: "u0", Err: errors.New("cargoship-test 1849 r4")}}
		readable := make([]*Manifest, n)
		prev := "u0"
		for i := range n {
			id := fmt.Sprintf("r%05d", i)
			readable[i] = &Manifest{UploadID: id, PreviousManifestID: prev, CreatedAt: at.Add(time.Duration(i) * time.Second)}
			prev = id
		}
		got := allocatedBy(func() { dependentsOfUnreadable(unreadable, readable) })
		assert.Less(t, got, uint64(limit), "bytes allocated for a chain of %d readable manifests", n)
		require.Len(t, unreadable[0].Dependents, n)
		assert.Equal(t, fmt.Sprintf("r%05d", n-1), unreadable[0].Dependents[0], "the furthest down the chain first")
		assert.Equal(t, "r00000", unreadable[0].Dependents[n-1])
	})
}

// BenchmarkDependentsOfUnreadable is round 4's case: 10000 manifests that
// can't be read, as under a disabled KMS key, beside 10000 that can.
func BenchmarkDependentsOfUnreadable(b *testing.B) {
	const n = 10000
	readable := make([]*Manifest, n)
	ids := make([]string, n)
	for i := range n {
		ids[i] = fmt.Sprintf("u%05d", i)
		readable[i] = &Manifest{UploadID: fmt.Sprintf("r%05d", i), PreviousManifestID: ids[i]}
	}
	b.ReportAllocs()
	for b.Loop() {
		unreadable := make([]UnreadableManifest, n)
		for i, id := range ids {
			unreadable[i].UploadID = id
		}
		dependentsOfUnreadable(unreadable, readable)
	}
}
