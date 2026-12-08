package cost

// An upload's cohorts (#1473). `balance --execute` writes new chunks and
// deletes the ones it vacated, so after a balance an upload's data in one
// class is in two parts that began at different times, at different prices,
// with minimums of their own: the chunks the upload wrote, and the chunks the
// balance wrote. Each balance's chunks are an entry of their own, a cohort,
// and every listing and deletion divides the upload's data among its open
// entries by (class, cohort), never by class alone, which would leave two
// open entries of one class that no deletion or reconcile can tell apart.
//
// A balance names each chunk it writes shard-N/chunk-rebalance-M.tar.zst (or
// .tar) under the upload's root, M its chunk ID, and numbers one run's chunks
// one after another (pipeline's executeRebalancing). Its entry records the
// lowest and highest M it wrote (ChunkRange), and is opened only once the
// manifest naming them is stored. A data object belongs to the cohort whose
// open entry's range holds its M; every other data object of the upload,
// chunk-rebalance-M or not, belongs to its own data's entry (no range):
//   - the chunks a balance before v0.52.0 wrote, which recorded no entry;
//   - the chunks of a balance whose manifest wasn't stored (a 412, a lost
//     write it kept, a cleanup that failed, a crash): nothing names them,
//     and the next balance numbers its chunks from the manifest's highest ID
//     plus a random offset, above or below theirs, so a range is exact, not
//     "from M on". Reconcile counts them in the upload's own entry, and
//     reports them (Unattributed). That errs low: the entry counts them
//     from the reconcile on, and its minimum started before theirs.
//
// A cohort's chunks are found by their range in the listing, never by the
// ledger: the listing gives each chunk-rebalance object with its ID, class
// and size (ListedUpload.Rebalance, AccrualDeletion.Chunks), as a subset of
// what it counts by class, and the planners divide them.

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
)

// ChunkRange is the chunk IDs of one balance's chunks, From to To.
type ChunkRange struct {
	From int64 `json:"from"`
	To   int64 `json:"to"`
}

// holds reports whether id is in r.
func (r ChunkRange) holds(id int64) bool { return id >= r.From && id <= r.To }

// key names r's cohort; "" is a nil r, the upload's own data.
func (r *ChunkRange) key() string {
	if r == nil {
		return ""
	}
	return fmt.Sprintf("%d-%d", r.From, r.To)
}

// String is r as chunk-rebalance-From to -To.
func (r ChunkRange) String() string {
	if r.From == r.To {
		return fmt.Sprintf("chunk-rebalance-%d", r.From)
	}
	return fmt.Sprintf("chunk-rebalance-%d to -%d", r.From, r.To)
}

// cohort names e's cohort: its range's key, "" for its upload's own data.
func (e *AccrualEntry) cohort() string { return e.Chunks.key() }

// validateChunks refuses a range that isn't one, one on an entry that can't
// have one, and a balance's entry without one, or that counts towards the
// volume quota: its data is counted by its upload's record.
func (e *AccrualEntry) validateChunks() error {
	r := e.Chunks
	switch {
	case r == nil && e.Origin == AccrualRebalanced:
		return fmt.Errorf("a %s entry with no chunk range", e.Origin)
	case r == nil:
		return nil
	case e.Origin != AccrualRebalanced && e.Origin != AccrualReconciled && (e.Origin != AccrualByHand || e.Hand.Op != HandReattribute):
		return fmt.Errorf("a chunk range on a %s entry: only a balance's, a reconcile's of its chunks, or a continuation of either, has one", e.Origin)
	case r.From < 0 || r.To < r.From:
		return fmt.Errorf("a chunk range of %d to %d, which isn't one", r.From, r.To)
	case e.RawBytes != 0:
		return fmt.Errorf("a cohort of %d raw bytes: a balance's chunks are counted by its upload's record, so they count none", e.RawBytes)
	}
	return nil
}

// ListedChunk is a data object of an upload a listing found named as a
// balance names the chunks it writes, shard-N/chunk-rebalance-M.tar[.zst]:
// its M, the storage class S3 lists it in, and its size.
type ListedChunk struct {
	ID    int64  `json:"id"`
	Class string `json:"class"`
	Bytes int64  `json:"bytes"`
}

// cohortRanges is the ranges of entries, each once, by From.
func cohortRanges(entries []*AccrualEntry) []ChunkRange {
	var out []ChunkRange
	for _, e := range entries {
		if e.Chunks != nil && !slices.Contains(out, *e.Chunks) {
			out = append(out, *e.Chunks)
		}
	}
	slices.SortFunc(out, func(a, b ChunkRange) int { return cmp.Or(cmp.Compare(a.From, b.From), cmp.Compare(a.To, b.To)) })
	return out
}

// cohortOf names the cohort of a balance chunk with id among rs: the range
// that holds it, the one that starts last when more than one does (ranges
// of two balances never overlap, but a ledger could hold one that does), and
// "" for none, the upload's own data.
func cohortOf(rs []ChunkRange, id int64) string {
	for i := len(rs) - 1; i >= 0; i-- {
		if rs[i].holds(id) {
			return rs[i].key()
		}
	}
	return ""
}

// rangeOf is the range in rs named key, nil for "" or none.
func rangeOf(rs []ChunkRange, key string) *ChunkRange {
	for _, r := range rs {
		if r.key() == key {
			return &r
		}
	}
	return nil
}

// classCohort is a class and a cohort of an upload's data.
type classCohort struct {
	class, cohort string
}

// compareClassCohort orders the upload's own data first, then the cohorts by
// key, and by class within each.
func compareClassCohort(a, b classCohort) int {
	return cmp.Or(cmp.Compare(a.cohort, b.cohort), cmp.Compare(a.class, b.class))
}

// splitListed divides data, what a listing found of an upload by class, and
// chunks, its balance chunks among it, into cohorts by rs. The upload's own
// data is what isn't a cohort's; unattributed is its balance chunks, which
// no range holds. A class left empty is dropped. Classes are as listed, not
// normalized, as reconcile has always compared them: a class S3 lists that
// CargoShip doesn't model is its own (#1903 N3).
func splitListed(data map[string]ListedClass, chunks []ListedChunk, rs []ChunkRange) (by map[classCohort]ListedClass, unattributed ListedClass) {
	by = make(map[classCohort]ListedClass, len(data))
	for class, m := range data {
		by[classCohort{class: class}] = m
	}
	for _, c := range chunks {
		class := c.Class
		k := cohortOf(rs, c.ID)
		if k == "" {
			unattributed.Bytes += c.Bytes
			unattributed.Objects++
			continue
		}
		own := by[classCohort{class: class}]
		own.Bytes, own.Objects = own.Bytes-c.Bytes, own.Objects-1
		by[classCohort{class: class}] = own
		m := by[classCohort{class: class, cohort: k}]
		m.Bytes, m.Objects = m.Bytes+c.Bytes, m.Objects+1
		by[classCohort{class: class, cohort: k}] = m
	}
	for k, m := range by {
		if m.Objects <= 0 && m.Bytes <= 0 {
			delete(by, k)
		}
	}
	return by, unattributed
}

// chunksWithin reports why chunks aren't a subset of data, by class as
// given (normalized or not, as data is), or "".
func chunksWithin(data map[string]ListedClass, chunks []ListedChunk) string {
	sums := map[string]ListedClass{}
	for _, c := range chunks {
		if c.ID < 0 || c.Bytes < 0 {
			return fmt.Sprintf("balance chunk %d of %d bytes isn't one", c.ID, c.Bytes)
		}
		s := sums[c.Class]
		s.Bytes, s.Objects = s.Bytes+c.Bytes, s.Objects+1
		sums[c.Class] = s
	}
	for _, class := range slices.Sorted(maps.Keys(sums)) {
		if s, m := sums[class], data[class]; s.Bytes > m.Bytes || s.Objects > m.Objects {
			return fmt.Sprintf("its balance chunks in %s, %d bytes in %d objects, are more than its data there, %d bytes in %d objects",
				class, s.Bytes, s.Objects, m.Bytes, m.Objects)
		}
	}
	return ""
}

// String names k: its class, and its cohort's balance chunks.
func (k classCohort) String() string {
	if k.cohort == "" {
		return k.class
	}
	return k.class + " (balance chunks " + k.cohort + ")"
}
