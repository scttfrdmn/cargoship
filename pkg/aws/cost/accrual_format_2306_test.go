package cost

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #2306: v0.53.0 added two optional fields to the accrual entries,
// small_objects (#2198) and resumed (#2199), but kept writing format 1.
// v0.52.x reads a format-1 document, and a save of its rewrites the document
// without either field, for good: v0.53.0 then bills those entries on their
// average object size, and a resumed upload's from its record, both erring
// low. A document that holds either field is format 2 now, which v0.52.x
// refuses (errAccrualNewerFormat), so it fails closed instead.

// formatOf is the "format" of the accrual document data.
func formatOf(t *testing.T, data []byte) int {
	t.Helper()
	var probe struct {
		Format int `json:"format"`
	}
	require.NoError(t, json.Unmarshal(data, &probe))
	return probe.Format
}

// formatLedger is a ledger of three projects, each in a shard of its own: an
// entry that records its small objects (alpha's, #2198), a resumed upload's
// entry (beta's, #2199), and one with neither (delta's).
func formatLedger(t *testing.T) AccrualLedger {
	t.Helper()
	start := day(2027, 1, 1)
	small := smallEntry(config.StorageClassStandardIA, append(sizesOf(40, 4<<10), sizesOf(4, 1<<20)...), start)
	small.ID, small.Project = "small", "alpha"
	resumed := resumedEntry(config.StorageClassStandardIA, gib, 10, gib/2, 5, start, start.Add(10*24*time.Hour))
	resumed.ID, resumed.Project = "resumed", "beta"
	plain := testEntry("plain", "delta", config.StorageClassStandard, gib, 1, start)
	shards := map[int]bool{accrualShard("alpha"): true, accrualShard("beta"): true, accrualShard("delta"): true}
	require.Len(t, shards, 3, "the test needs three shards")
	l := AccrualLedger{Entries: []AccrualEntry{small, resumed, plain}}
	require.NoError(t, l.Validate())
	return l
}

// asV053Wrote is data, an accrual document this build wrote, as v0.53.0
// wrote it: the same bytes, of format 1.
func asV053Wrote(data []byte) []byte {
	return bytes.Replace(data, []byte(`"format": 2,`), []byte(`"format": 1,`), 1)
}

// TestAccrualFormat_SmallObjectsOrResumedAreFormat2 pins #2306: a document
// that holds an entry's small objects or resumed runs is written in format
// 2, which v0.52.x and v0.53.0 refuse rather than erase them. One that holds
// neither stays format 1, which every release since v0.52.0 reads, as it
// loses nothing there: a local store's file, and an S3 store's meta.json
// and each shard, by what each holds.
func TestAccrualFormat_SmallObjectsOrResumedAreFormat2(t *testing.T) {
	l := formatLedger(t)

	t.Run("local", func(t *testing.T) {
		dir := t.TempDir()
		store := &localAccrualStore{budget: localStore{path: filepath.Join(dir, "budgets.json")}}
		file := filepath.Join(dir, "budgets.accrual.json")
		for _, tt := range []struct {
			name    string
			entries []AccrualEntry
			want    int
		}{
			{"small objects", l.Entries[:1], 2},
			{"resumed", l.Entries[1:2], 2},
			{"neither", l.Entries[2:], 1},
			{"all three", l.Entries, 2},
		} {
			require.NoError(t, store.saveAccrual(AccrualLedger{Entries: tt.entries}, ""), tt.name)
			data, err := os.ReadFile(file) //nolint:gosec // the test's own temp path
			require.NoError(t, err)
			assert.Equal(t, tt.want, formatOf(t, data), tt.name)
			got, err := store.loadAccrual()
			require.NoError(t, err, "%s: this build reads it", tt.name)
			sameLedger(t, AccrualLedger{Entries: tt.entries}, got.ledger, tt.name)
		}
	})

	t.Run("s3", func(t *testing.T) {
		f := newFakeS3()
		store := newTestS3Store(f).accrualStore().(*s3AccrualStore)
		r, err := store.loadAccrual()
		require.NoError(t, err)
		require.NoError(t, store.saveAccrual(l, r.token))
		for key, want := range map[string]int{
			store.metaKey():                       1,
			store.shardKey(accrualShard("alpha")): 2,
			store.shardKey(accrualShard("beta")):  2,
			store.shardKey(accrualShard("delta")): 1,
		} {
			require.Contains(t, f.objects, key)
			assert.Equal(t, want, formatOf(t, f.objects[key]), key)
		}
		got, err := store.loadAccrual()
		require.NoError(t, err, "this build reads both formats")
		sameLedger(t, l, got.ledger, "round trip")
	})
}

// TestAccrualFormat_ReadsWhatV053WroteAndProtectsIt: a document v0.53.0
// wrote, of format 1 with either field, is read with both kept, and this
// build's next save writes it again as format 2, though nothing else in it
// changed, so a v0.52.x save can no longer erase what it holds (#2306).
func TestAccrualFormat_ReadsWhatV053WroteAndProtectsIt(t *testing.T) {
	l := formatLedger(t)

	t.Run("local", func(t *testing.T) {
		data, err := encodeDoc(accrualDoc{Entries: l.Entries})
		require.NoError(t, err)
		dir := t.TempDir()
		store := &localAccrualStore{budget: localStore{path: filepath.Join(dir, "budgets.json")}}
		file := filepath.Join(dir, "budgets.accrual.json")
		require.NoError(t, os.WriteFile(file, asV053Wrote(data), 0o600))
		got, err := store.loadAccrual()
		require.NoError(t, err)
		sameLedger(t, l, got.ledger, "v0.53.0's file")
		require.NoError(t, store.saveAccrual(got.ledger, got.token))
		after, err := os.ReadFile(file) //nolint:gosec // the test's own temp path
		require.NoError(t, err)
		assert.Equal(t, 2, formatOf(t, after), "written again as format 2")
	})

	t.Run("s3", func(t *testing.T) {
		f := newFakeS3()
		store := newTestS3Store(f).accrualStore().(*s3AccrualStore)
		r, err := store.loadAccrual()
		require.NoError(t, err)
		require.NoError(t, store.saveAccrual(l, r.token))
		was := map[string][]byte{}
		for key, data := range f.objects {
			was[key] = asV053Wrote(data)
			f.objects[key] = was[key]
		}

		store = newTestS3Store(f).accrualStore().(*s3AccrualStore)
		got, err := store.loadAccrual()
		require.NoError(t, err)
		sameLedger(t, l, got.ledger, "v0.53.0's shards")
		require.NoError(t, store.saveAccrual(got.ledger, got.token))
		for key, want := range map[string]int{
			store.metaKey():                       1,
			store.shardKey(accrualShard("alpha")): 2,
			store.shardKey(accrualShard("beta")):  2,
			store.shardKey(accrualShard("delta")): 1,
		} {
			assert.Equal(t, want, formatOf(t, f.objects[key]), key)
			assert.Equal(t, want == 1, bytes.Equal(was[key], f.objects[key]), "%s: only a shard that holds either field is written again", key)
		}
	})
}
