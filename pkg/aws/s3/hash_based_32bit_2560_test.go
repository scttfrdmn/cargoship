package s3

import (
	"fmt"
	"math"
	"testing"
)

// TestDistributeArchives_HashBasedOn32Bit pins #2560. Under hash_based load
// balancing, distributeArchives converted a key's FNV-32a hash, a uint32, to
// an int and then took the modulo by the batch count. On a 32-bit build an
// int is 32 bits wide, so a hash of 2^31 or more (about half of all keys)
// converted to a negative int. Go's % keeps the dividend's sign, so the
// index was negative and the append panicked. The modulo is now taken in
// uint32, so each archive lands in batch hash % n on every build: the batch
// a 64-bit build has always put it in. Every key here hashes that high, so
// only a 32-bit build could fail; the "Build Tags Compile (linux/386)" job
// runs this test there.
func TestDistributeArchives_HashBasedOn32Bit(t *testing.T) {
	keys := []string{
		"archive1", "archive2", "archive3",
		"archives/a.tar.zst", "archives/b.tar.zst", "archives/c.tar.zst", "archives/d.tar.zst",
	}
	// The batch each key lands in: its hash modulo the batch count, as a
	// 64-bit build has always computed it.
	want := map[int][]int{
		1: {0, 0, 0, 0, 0, 0, 0},
		2: {0, 1, 0, 0, 1, 0, 1},
		3: {2, 2, 0, 2, 0, 1, 1},
		7: {4, 5, 0, 3, 1, 4, 4},
	}
	u := &ParallelUploader{config: ParallelConfig{LoadBalancing: "hash_based"}}
	archives := make([]Archive, len(keys))
	for i, k := range keys {
		if h := u.hashArchiveKey(k); h <= math.MaxInt32 {
			t.Fatalf("%s hashes to %d, which a 32-bit int holds; the test needs keys that hash above %d",
				k, h, math.MaxInt32)
		}
		archives[i] = Archive{Key: k, Size: int64(100 * (i + 1))}
	}

	for _, n := range []int{1, 2, 3, 7} {
		t.Run(fmt.Sprintf("%d prefixes", n), func(t *testing.T) {
			prefixes := make([]string, n)
			for i := range prefixes {
				prefixes[i] = fmt.Sprintf("archives/%02x/", i)
			}
			batches := u.distributeArchives(archives, prefixes)
			if len(batches) != n {
				t.Fatalf("got %d batches, want %d", len(batches), n)
			}
			at := map[string]int{}
			for b, batch := range batches {
				for _, a := range batch.Archives {
					at[a.Key] = b
				}
			}
			if len(at) != len(keys) {
				t.Fatalf("%d of %d archives were placed: %v", len(at), len(keys), at)
			}
			for i, k := range keys {
				if got, ok := at[k]; !ok || got != want[n][i] {
					t.Errorf("%s is in batch %d (placed: %t), want %d", k, got, ok, want[n][i])
				}
			}
		})
	}
}
