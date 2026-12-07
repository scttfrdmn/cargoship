package cmd

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// TestAccrualDeletionOf pins what a deletion records of an upload (#1473):
// what it deleted is what the listing before found, S3 confirmed deleted and
// the listing after doesn't find; what is left is what the listing after
// finds, never the listing before less what was deleted.
func TestAccrualDeletionOf(t *testing.T) {
	const (
		chunk0  = "p/uploads/u1/shard-00/chunk-0000.tar.zst"
		chunk1  = "p/uploads/u1/shard-01/chunk-0001.tar.zst"
		chunk2  = "p/uploads/u1/shard-02/chunk-0002.tar.zst"
		file    = "p/uploads/u1/files/a.txt"
		final   = "p/uploads/u1/manifest.json.gz"
		partial = "p/uploads/u1/manifest.partial.json.gz"
		backup  = "p/uploads/u1/manifest.json.gz.pre-compact.bak"
		legacy  = "p//uploads/u1/shard-00/chunk-0000.tar.zst" // a writer before #1012, given "p/"
		sibling = "p/uploads/u10/shard-00/chunk-0000.tar.zst" // u10, whose ID u1 prefixes
		other   = "p/uploads/u2/shard-00/chunk-0000.tar.zst"
		loose   = "p/notes.txt"
	)
	std := string(s3types.ObjectStorageClassStandard)
	gl := string(s3types.ObjectStorageClassGlacier)
	all := map[string]listedObject{
		chunk0: {std, 100}, chunk1: {std, 200}, chunk2: {std, 400}, file: {gl, 50},
		final: {std, 10}, partial: {std, 5}, backup: {std, 7}, legacy: {std, 100},
		sibling: {std, 1000}, other: {std, 2000}, loose: {std, 3000},
	}
	pick := func(keys ...string) map[string]listedObject {
		out := map[string]listedObject{}
		for _, k := range keys {
			out[k] = all[k]
		}
		return out
	}
	set := func(keys ...string) map[string]bool {
		out := map[string]bool{}
		for _, k := range keys {
			out[k] = true
		}
		return out
	}
	u1 := uploadAt{prefix: "p", id: "u1"}
	everyKey := []string{chunk0, chunk1, chunk2, file, final, partial, backup, sibling, other, loose}
	tests := []struct {
		name      string
		u         uploadAt
		before    map[string]listedObject
		confirmed map[string]bool
		after     map[string]listedObject
		want      cost.AccrualDeletion
		ok        bool
	}{
		{
			name:      "every object deleted, other uploads left: whole",
			u:         u1,
			before:    pick(everyKey...),
			confirmed: set(chunk0, chunk1, chunk2, file, final, partial, backup),
			after:     pick(sibling, other, loose),
			want:      cost.AccrualDeletion{UploadID: "u1", Location: "s3://b/p", Reason: cost.CloseDelete, Whole: true},
			ok:        true,
		},
		{
			name:      "its data gone, its manifest and control objects left: whole",
			u:         u1,
			before:    pick(chunk0, chunk1, file, final, partial, backup),
			confirmed: set(chunk0, chunk1, file),
			after:     pick(final, partial, backup),
			want:      cost.AccrualDeletion{UploadID: "u1", Location: "s3://b/p", Reason: cost.CloseDelete, Whole: true},
			ok:        true,
		},
		{
			name:      "S3 refused some: what it confirmed, by class, and what is listed left",
			u:         u1,
			before:    pick(chunk0, chunk1, file, final),
			confirmed: set(chunk0, file),
			after:     pick(chunk1, final),
			want: cost.AccrualDeletion{UploadID: "u1", Location: "s3://b/p", Reason: cost.CloseDelete, Classes: map[string]cost.DeletedClass{
				std: {DeletedBytes: 100, DeletedObjects: 1, RemainingBytes: 200, RemainingObjects: 1},
				gl:  {DeletedBytes: 50, DeletedObjects: 1},
			}},
			ok: true,
		},
		{
			// Another prune deleted chunk1 meanwhile. Left is what the
			// listing after finds, chunk2, not the listing before less
			// chunk0 (chunk1 and chunk2), which would leave chunk1 open.
			name:      "a deletion racing another: left is what is listed after",
			u:         u1,
			before:    pick(chunk0, chunk1, chunk2, file),
			confirmed: set(chunk0),
			after:     pick(chunk2, file),
			want: cost.AccrualDeletion{UploadID: "u1", Location: "s3://b/p", Reason: cost.CloseDelete, Classes: map[string]cost.DeletedClass{
				std: {DeletedBytes: 100, DeletedObjects: 1, RemainingBytes: 400, RemainingObjects: 1},
			}},
			ok: true,
		},
		{
			name:      "a key S3 confirmed deleted and listed after was stored again: not deleted",
			u:         u1,
			before:    pick(chunk0, chunk1),
			confirmed: set(chunk0, chunk1),
			after:     pick(chunk0),
			want: cost.AccrualDeletion{UploadID: "u1", Location: "s3://b/p", Reason: cost.CloseDelete, Classes: map[string]cost.DeletedClass{
				std: {DeletedBytes: 200, DeletedObjects: 1, RemainingBytes: 100, RemainingObjects: 1},
			}},
			ok: true,
		},
		{
			name:      "only a control object deleted, its data left: nothing to record",
			u:         u1,
			before:    pick(chunk0, partial),
			confirmed: set(partial),
			after:     pick(chunk0),
			want:      cost.AccrualDeletion{UploadID: "u1", Location: "s3://b/p", Reason: cost.CloseDelete},
		},
		{
			name:      "nothing of it deleted: nothing to record",
			u:         u1,
			before:    pick(everyKey...),
			confirmed: set(sibling, other, loose),
			after:     pick(chunk0, chunk1, chunk2, file, final),
			want:      cost.AccrualDeletion{UploadID: "u1", Location: "s3://b/p", Reason: cost.CloseDelete},
		},
		{
			name:      "an object listed after it was confirmed deleted counts as stored",
			u:         u1,
			before:    pick(chunk0),
			confirmed: set(chunk0),
			after:     pick(chunk0),
			want:      cost.AccrualDeletion{UploadID: "u1", Location: "s3://b/p", Reason: cost.CloseDelete},
		},
		{
			name:      "an upload given with a slash: its pre-#1012 root counts, its location doesn't keep the slash",
			u:         uploadAt{prefix: "p/", id: "u1"},
			before:    pick(legacy, chunk1),
			confirmed: set(legacy),
			after:     pick(chunk1),
			want: cost.AccrualDeletion{UploadID: "u1", Location: "s3://b/p", Reason: cost.CloseDelete, Classes: map[string]cost.DeletedClass{
				std: {DeletedBytes: 100, DeletedObjects: 1, RemainingBytes: 200, RemainingObjects: 1},
			}},
			ok: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := accrualDeletionOf("b", tt.u, cost.CloseDelete, tt.before, tt.after, tt.confirmed)
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestListedObjectOf: an object S3 lists with no class is STANDARD, as
// reconcile counts it.
func TestListedObjectOf(t *testing.T) {
	assert.Equal(t, listedObject{class: "STANDARD", size: 3}, listedObjectOf(s3types.Object{Size: aws.Int64(3)}))
	assert.Equal(t, listedObject{class: "GLACIER_IR", size: 4},
		listedObjectOf(s3types.Object{Size: aws.Int64(4), StorageClass: s3types.ObjectStorageClassGlacierIr}))
}

// TestConfirmedKeys: the keys a deletion confirmed are those of the batches
// it finished, but the ones S3 refused. A batch whose request failed, and
// every one after it, confirms none.
func TestConfirmedKeys(t *testing.T) {
	keys := make([]string, 1500)
	for i := range keys {
		keys[i] = fmt.Sprintf("k%04d", i)
	}
	refused := func(ks ...string) []s3types.Error {
		out := make([]s3types.Error, len(ks))
		for i, k := range ks {
			out[i] = s3types.Error{Key: aws.String(k), Code: aws.String("AccessDenied")}
		}
		return out
	}
	tests := []struct {
		name    string
		keys    []string
		deleted int
		failed  []s3types.Error
		want    []string
	}{
		{"all deleted", keys[:3], 3, nil, keys[:3]},
		{"one refused", keys[:3], 2, refused(keys[1]), []string{keys[0], keys[2]}},
		{"the second batch's request failed", keys, 998, refused(keys[5], keys[6]), append(append([]string{}, keys[:5]...), keys[7:1000]...)},
		{"the first batch's request failed", keys, 0, nil, []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, confirmedKeys(tt.keys, tt.deleted, tt.failed))
		})
	}
}

// TestUploadsOfKey: a deletion records the uploads the keys it deleted are
// objects of (#1941 review), at any depth under what it deletes, and a
// writer's before #1012 as its prefix's.
func TestUploadsOfKey(t *testing.T) {
	tests := []struct {
		key  string
		want []uploadAt
	}{
		{"p/uploads/u1/shard-00/chunk-0000.tar.zst", []uploadAt{{"p", "u1"}}},
		{"p//uploads/u1/shard-00/chunk-0000.tar.zst", []uploadAt{{"p", "u1"}}},
		{"uploads/u1/manifest.json.gz", []uploadAt{{"", "u1"}}},
		{"/uploads/u1/manifest.json.gz", []uploadAt{{"", "u1"}}},
		{"nas/writers/w1/uploads/u2/files/a.txt", []uploadAt{{"nas/writers/w1", "u2"}}},
		// A segment named uploads in an object's name: each reading, the one
		// that isn't an upload matching no entry.
		{"p/uploads/u1/files/uploads/2024/a.txt", []uploadAt{{"p", "u1"}, {"p/uploads/u1/files", "2024"}}},
		{"p/myuploads/u1/a.txt", nil},
		{"p/uploads/u1", nil},
		{"p/uploads/u1/", nil},
		{"p/notes.txt", nil},
	}
	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			assert.Equal(t, tt.want, uploadsOfKey(tt.key))
		})
	}
}

// TestWithUploadsOf: what a deletion set out to delete comes first, then the
// other uploads its keys are objects of, sorted, each once, a prefix given
// with a slash as the one without.
func TestWithUploadsOf(t *testing.T) {
	got := withUploadsOf([]uploadAt{{"p/", "u3"}, {"p", "u3"}}, []string{
		"p/uploads/u3/manifest.json.gz",
		"p/uploads/u2/files/c.txt",
		"p/uploads/u1/files/a.txt",
		"p//uploads/u1/files/b.txt",
		"p/notes.txt",
	})
	assert.Equal(t, []uploadAt{{"p", "u3"}, {"p", "u1"}, {"p", "u2"}}, got)
}

// TestByUpload: a listing divided by the uploads its objects are objects of.
func TestByUpload(t *testing.T) {
	a := listedObject{"STANDARD", 1}
	got := byUpload(map[string]listedObject{
		"p/uploads/u1/files/a.txt": a, "p//uploads/u1/files/b.txt": a, "p/uploads/u10/files/a.txt": a, "p/notes.txt": a,
	})
	assert.Equal(t, map[uploadAt]map[string]listedObject{
		{"p", "u1"}:  {"p/uploads/u1/files/a.txt": a, "p//uploads/u1/files/b.txt": a},
		{"p", "u10"}: {"p/uploads/u10/files/a.txt": a},
	}, got)
}

// TestUploadsWithOpenEntries: a deletion records the uploads the ledger has
// an open entry of, located or not, never one only closed or carried.
func TestUploadsWithOpenEntries(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	entry := func(id, upload, location string, origin cost.AccrualOrigin, closed bool) cost.AccrualEntry {
		e := cost.AccrualEntry{ID: id, Project: "p", UploadID: upload, Location: location, Class: cargoconfig.StorageClassStandard,
			RawBytes: 10, Start: start, AccrueFrom: start, Origin: origin}
		if closed {
			e.Closes = []cost.AccrualClose{{ID: "c-" + id, At: start.Add(time.Hour), Whole: true, Reason: cost.CloseDelete}}
		}
		return e
	}
	l := cost.AccrualLedger{Entries: []cost.AccrualEntry{
		entry("e1", "u1", "s3://b/p", cost.AccrualFromRecord, false),
		entry("e2", "u2", "", cost.AccrualAdopted, false),
		entry("e3", "u3", "s3://b/p", cost.AccrualFromRecord, true),
		entry("e4", "u4", "s3://b/p", cost.AccrualCarried, false),
	}}
	assert.Equal(t, map[string]bool{"u1": true, "u2": true}, uploadsWithOpenEntries(l))
}

// TestPrintDeletions_ShowsNet: the early deletion a deletion booked is given
// as cost output gives an amount, net with list and savings beside it when
// it has savings (#1941 review), as budgets count net.
func TestPrintDeletions_ShowsNet(t *testing.T) {
	var w, errW bytes.Buffer
	printDeletions(&w, &errW, []cost.DeletionReport{{Closed: []cost.DeletionClose{
		{Code: cost.DeletionClosed, EarlyDeletion: pricelist.NewAmount(2, 1.5)},
	}}}, "what was deleted", "the deleted uploads")
	assert.Equal(t, "💰 Budget store: closed 1 accrual entry of what was deleted, booking $1.50 net (list $2.00, savings $0.50) "+
		"of early deletion (the rest of its storage class's minimum duration).\n", w.String())
	assert.Empty(t, errW.String())
}

// TestPrintOverruns: each budget an early deletion took, or left, over its
// cost limit is named, with its limit and what its window accrued, and that
// it isn't enforced yet (#1941 review, Q1).
func TestPrintOverruns(t *testing.T) {
	var errW bytes.Buffer
	printOverruns(&errW, []cost.BudgetOverrun{
		{Project: "p", Limit: 5, Booked: pricelist.NewAmount(2, 2), Accrued: pricelist.NewAmount(6, 6), Crossed: true, Since: "2026-11-01"},
		{Limit: 1, Booked: pricelist.NewAmount(2, 2), Accrued: pricelist.NewAmount(9, 9)},
	}, "the early deletion it booked")
	lines := strings.Split(strings.TrimSuffix(errW.String(), "\n"), "\n")
	require.Len(t, lines, 2)
	assert.Equal(t, `⚠️  Budget: the early deletion it booked ($2.00) takes project "p"'s cost budget of $5.00 over: $6.00 accrued in its window`+
		` (`+windowCaveat(false, "2026-11-01")+"). `cargoship budget status` shows it.", lines[0])
	assert.Equal(t, `⚠️  Budget: the early deletion it booked ($2.00) adds to the global cost budget of $1.00, which was already over: `+
		`$9.00 accrued in its window (`+windowCaveat(true, "")+"). `cargoship budget status` shows it.", lines[1])
}
