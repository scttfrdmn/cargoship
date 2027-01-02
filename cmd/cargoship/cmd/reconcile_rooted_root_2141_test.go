package cmd

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// originAs2141 rewrites the origin of every accrual entry of upload id in
// ledger, the budget store's accrual ledger, as origin.
func originAs2141(t *testing.T, ledger, id string, origin cost.AccrualOrigin) {
	t.Helper()
	var doc map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(fileBytes(t, ledger), &doc))
	var entries []map[string]any
	require.NoError(t, json.Unmarshal(doc["entries"], &entries))
	n := 0
	for _, e := range entries {
		if e["upload_id"] == id {
			e["origin"] = string(origin)
			// #3011: an entry of another origin records no resume, and an
			// adoption of a release's record accrues from the record.
			if r, ok := e["resumed"].(map[string]any); ok && origin != cost.AccrualFromRecord {
				e["start"], e["accrue_from"] = r["at"], r["at"]
				delete(e, "resumed")
			}
			n++
		}
	}
	require.Positive(t, n, "an entry of %s", id)
	raw, err := json.Marshal(entries)
	require.NoError(t, err)
	doc["entries"] = raw
	data, err := json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(ledger, data, 0o600))
	for _, e := range accrualEntryOf(t, id) {
		require.Equal(t, origin, e.Origin, "the store reads back")
	}
}

// TestRootedEntries pins the allowlist of #2141 (b): reconcile skips the
// rooted roots of an upload only when a record of the storing command
// (record) at the location, open or closed, says a v0.52.0+ build stored it
// there, under the normalized prefix, and no entry keeps a rooted location,
// as the record of a version found stored does for one whose manifest
// records "/p" (foundLocation). #2581 review, I2: a lifecycle class change
// or a move closes the record and opens a reconcile's entry of the same
// data, which it listed on every run. An open entry adopted, by hand, of
// carried totals or of an origin this build doesn't know lists them beside a
// record; one of `balance --execute` (rebalance) proves nothing, since it can
// run on an upload held rooted, and is no record.
func TestRootedEntries(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	entry := func(upload, location string, origin cost.AccrualOrigin, closed bool) cost.AccrualEntry {
		e := cost.AccrualEntry{ID: upload + "-" + string(origin) + location, Project: "p", UploadID: upload, Location: location,
			Class: cargoconfig.StorageClassStandard, RawBytes: 10, Start: start, AccrueFrom: start, Origin: origin}
		if closed {
			e.ID += "-closed"
			e.Closes = []cost.AccrualClose{{ID: "c-" + e.ID, At: start.Add(time.Hour), Whole: true, Reason: cost.CloseDelete}}
		}
		return e
	}
	for _, tc := range []struct {
		name    string
		entries []cost.AccrualEntry
		lists   bool
	}{
		{"a record", []cost.AccrualEntry{entry("V", "s3://b/p", cost.AccrualFromRecord, false)}, false},
		{"a rebalance", []cost.AccrualEntry{entry("V", "s3://b/p", cost.AccrualRebalanced, false)}, true},
		{"a record and a rebalance", []cost.AccrualEntry{entry("V", "s3://b/p", cost.AccrualFromRecord, false),
			entry("V", "s3://b/p/", cost.AccrualRebalanced, false)}, false},
		{"an adoption", []cost.AccrualEntry{entry("V", "s3://b/p", cost.AccrualAdopted, false)}, true},
		{"carried totals", []cost.AccrualEntry{entry("V", "s3://b/p", cost.AccrualCarried, false)}, true},
		{"a reconcile's", []cost.AccrualEntry{entry("V", "s3://b/p", cost.AccrualReconciled, false)}, true},
		{"a change by hand", []cost.AccrualEntry{entry("V", "s3://b/p", cost.AccrualByHand, false)}, true},
		{"an origin this build doesn't know", []cost.AccrualEntry{entry("V", "s3://b/p", "imported", false)}, true},
		{"a record beside an adoption", []cost.AccrualEntry{entry("V", "s3://b/p", cost.AccrualFromRecord, false),
			entry("V", "s3://b/p", cost.AccrualAdopted, false)}, true},
		{"an adoption beside a record", []cost.AccrualEntry{entry("V", "s3://b/p", cost.AccrualAdopted, false),
			entry("V", "s3://b/p", cost.AccrualFromRecord, false)}, true},
		{"a record at a rooted location", []cost.AccrualEntry{entry("V", "s3://b//p", cost.AccrualFromRecord, false)}, true},
		{"a record at s3://b//p/", []cost.AccrualEntry{entry("V", "s3://b//p/", cost.AccrualFromRecord, false)}, true},
		{"a record beside a closed adoption", []cost.AccrualEntry{entry("V", "s3://b/p", cost.AccrualAdopted, true),
			entry("V", "s3://b/p", cost.AccrualFromRecord, false)}, false},
		{"a record here, an adoption elsewhere", []cost.AccrualEntry{entry("V", "s3://b/p", cost.AccrualFromRecord, false),
			entry("V", "s3://b/q", cost.AccrualAdopted, false)}, false},
		// #2581 review, I2: the record a class change or a move closed.
		{"a closed record beside a reconcile's", []cost.AccrualEntry{entry("V", "s3://b/p", cost.AccrualFromRecord, true),
			entry("V", "s3://b/p", cost.AccrualReconciled, false)}, false},
		{"a closed record beside a rebalance", []cost.AccrualEntry{entry("V", "s3://b/p", cost.AccrualFromRecord, true),
			entry("V", "s3://b/p", cost.AccrualRebalanced, false)}, false},
		{"a closed record beside a change by hand", []cost.AccrualEntry{entry("V", "s3://b/p", cost.AccrualFromRecord, true),
			entry("V", "s3://b/p", cost.AccrualByHand, false)}, true},
		{"a closed record beside an adoption", []cost.AccrualEntry{entry("V", "s3://b/p", cost.AccrualFromRecord, true),
			entry("V", "s3://b/p", cost.AccrualAdopted, false)}, true},
		{"a closed record at a rooted location beside a reconcile's", []cost.AccrualEntry{
			entry("V", "s3://b//p", cost.AccrualFromRecord, true), entry("V", "s3://b/p", cost.AccrualReconciled, false)}, true},
		{"a closed rebalance beside a reconcile's", []cost.AccrualEntry{entry("V", "s3://b/p", cost.AccrualRebalanced, true),
			entry("V", "s3://b/p", cost.AccrualReconciled, false)}, true},
		{"a closed record elsewhere beside a reconcile's", []cost.AccrualEntry{
			entry("V", "s3://b/q", cost.AccrualFromRecord, true), entry("V", "s3://b/p", cost.AccrualReconciled, false)}, true},
		{"no entry here", []cost.AccrualEntry{entry("V", "s3://b/q", cost.AccrualFromRecord, false)}, true},
		{"none", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rooted := rootedEntries(cost.AccrualLedger{Entries: tc.entries}, "s3://b/p")
			assert.Equal(t, tc.lists, rooted("V"))
			assert.True(t, rooted("W"), "an upload with no entry here is listed")
		})
	}
}

// TestRootedEntries_ADroppedRecord pins #2587: settlement drops a record a
// class change or a move closed, and the project's digest keeps its upload
// and location (cost.AccrualDigest.Recorded). That is the same proof as the
// record's own, but only of the upload at the location both name, in any
// project's digest: never the upload ID alone, which two datasets can
// share, nor another upload's at the location. One at a rooted location
// says the opposite, and an open entry of an origin that lists the roots
// beside a record lists them beside it too.
func TestRootedEntries_ADroppedRecord(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	open := func(origin cost.AccrualOrigin) cost.AccrualEntry {
		return cost.AccrualEntry{ID: "V-" + string(origin), Project: "p", UploadID: "V", Location: "s3://b/p",
			Class: cargoconfig.StorageClassStandard, RawBytes: 10, Start: start, AccrueFrom: start, Origin: origin}
	}
	rec := func(upload, location string) cost.AccrualRecorded {
		return cost.AccrualRecorded{UploadID: upload, Location: location}
	}
	for _, tc := range []struct {
		name    string
		origin  cost.AccrualOrigin
		digests map[string][]cost.AccrualRecorded
		lists   bool
	}{
		{"none", cost.AccrualReconciled, nil, true},
		{"here", cost.AccrualReconciled, map[string][]cost.AccrualRecorded{"p": {rec("V", "s3://b/p")}}, false},
		{"here, spelled with a slash", cost.AccrualReconciled, map[string][]cost.AccrualRecorded{"p": {rec("V", "s3://b/p/")}}, false},
		{"in another project's digest", cost.AccrualReconciled, map[string][]cost.AccrualRecorded{"q": {rec("V", "s3://b/p")}}, false},
		{"beside a rebalance", cost.AccrualRebalanced, map[string][]cost.AccrualRecorded{"p": {rec("V", "s3://b/p")}}, false},
		{"elsewhere in the bucket", cost.AccrualReconciled, map[string][]cost.AccrualRecorded{"p": {rec("V", "s3://b/q")}}, true},
		{"in another bucket", cost.AccrualReconciled, map[string][]cost.AccrualRecorded{"p": {rec("V", "s3://c/p")}}, true},
		{"another upload's here", cost.AccrualReconciled, map[string][]cost.AccrualRecorded{"p": {rec("W", "s3://b/p")}}, true},
		{"at a rooted location", cost.AccrualReconciled, map[string][]cost.AccrualRecorded{"p": {rec("V", "s3://b//p")}}, true},
		{"here and at a rooted location", cost.AccrualReconciled,
			map[string][]cost.AccrualRecorded{"p": {rec("V", "s3://b//p"), rec("V", "s3://b/p")}}, true},
		{"here, and rooted in another project's", cost.AccrualReconciled,
			map[string][]cost.AccrualRecorded{"p": {rec("V", "s3://b/p")}, "q": {rec("V", "s3://b//p/")}}, true},
		{"beside an adoption", cost.AccrualAdopted, map[string][]cost.AccrualRecorded{"p": {rec("V", "s3://b/p")}}, true},
		{"beside a change by hand", cost.AccrualByHand, map[string][]cost.AccrualRecorded{"p": {rec("V", "s3://b/p")}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := cost.AccrualLedger{Entries: []cost.AccrualEntry{open(tc.origin)}}
			for p, recorded := range tc.digests {
				if l.Digests == nil {
					l.Digests = map[string]cost.AccrualDigest{}
				}
				l.Digests[p] = cost.AccrualDigest{SettledThrough: start, Recorded: recorded}
			}
			rooted := rootedEntries(l, "s3://b/p")
			assert.Equal(t, tc.lists, rooted("V"))
			assert.True(t, rooted("X"), "an upload with no entry here is listed")
		})
	}
}

// TestReconcileRootedRoots: the rooted roots of an upload with an entry at
// a prefix, as a release before v0.44.0 stored its objects for s3://b//p,
// for s3://b//p/, and, where path.Join changes p, a direct upload's files.
func TestReconcileRootedRoots(t *testing.T) {
	for prefix, want := range map[string][]string{
		"p":     {"/p/uploads/V/", "/p//uploads/V/"},
		"a/b":   {"/a/b/uploads/V/", "/a/b//uploads/V/"},
		"x//y":  {"/x//y/uploads/V/", "/x//y//uploads/V/", "/x/y/uploads/V/"},
		"x/./y": {"/x/./y/uploads/V/", "/x/./y//uploads/V/", "/x/y/uploads/V/"},
		"":      nil,
	} {
		assert.Equal(t, want, reconcileRootedRoots(prefix, "V"), "prefix %q", prefix)
		var bases []string
		for _, root := range want {
			bases = append(bases, strings.TrimSuffix(root, "V/"))
		}
		assert.Equal(t, bases, reconcileRootedBases(prefix), "prefix %q: the uploads prefixes listed once (#2581 review, I3)", prefix)
	}
}

// TestBudgetReconcile_HoldsAnUploadWhoseDataIsUnderItsRootedRoot pins #2141
// (b). A release before v0.44.0 stored an upload to s3://b//p under
// /p/uploads/<id>/ (its sync, of s3://b//p/, under /p//uploads/<id>/; a
// direct upload's files to s3://b//x//y under /x/y/uploads/<id>/), and a
// v0.44.0–v0.51.1 resume of its state stored the data there and the
// manifest under p/uploads/<id>/. With that manifest removed by hand, a
// reconcile of s3://b/p found nothing of V, and closed its entry as gone,
// while S3 bills what is under the rooted root, which errs low. It lists
// those roots now, for an entry whose origin may stand for such data, and
// holds it unmeasured while they hold objects, or while S3 denies listing
// them, saying what to do then. An entry a v0.52.0+ storing command recorded
// is closed as before, its roots unlisted, unless its location keeps the
// rooted spelling, as foundLocation keeps it.
func TestBudgetReconcile_HoldsAnUploadWhoseDataIsUnderItsRootedRoot(t *testing.T) {
	// #2581 review: each uploads prefix is listed once, and every one S3
	// denies is named (N1), with the grant for each; the close by hand takes
	// --note (I4).
	const deniedP = `no manifest of it is stored under "s3://b/p" to name its objects, and S3 denied listing ` +
		`"s3://b//p/uploads/", where a release before v0.52.0 stored an upload to s3://b//p and "s3://b//p//uploads/", ` +
		`where a release before v0.52.0 stored an upload to s3://b//p/ (api error AccessDenied: Access Denied), so whether ` +
		`objects of it are stored there can't be told: reconcile counts none of its data, since a count without them would ` +
		`book them as deleted. It holds the entry until those listings succeed: allow s3:ListBucket on bucket "b" for the ` +
		`prefixes "/p/uploads/" and "/p//uploads/", or, once nothing of the upload is stored there, close the entry by hand ` +
		"with `cargoship budget entry close <project-id> --upload V --location s3://b/p --class <class> --at <time> " +
		"--note \"<why>\" --apply`"
	held := func(location, root, where string) string {
		return fmt.Sprintf(`no manifest of it is stored under %q to name its objects, and %q, where %s, holds objects: reconcile `+
			`counts none of its data, since a count without them would book them as deleted`, location, "s3://b/"+root, where)
	}
	for _, tc := range []struct {
		name     string
		location string // V's entry's, as recorded
		origin   cost.AccrualOrigin
		stored   []string // V's objects under its rooted roots
		denied   []string // the rooted uploads prefixes S3 denies listing
		why      string   // why V is held, "" for closed as gone
		unlisted bool     // its rooted roots aren't listed
	}{
		{name: "an adoption, its data under /p/uploads/V/", location: "s3://b/p", origin: cost.AccrualAdopted,
			stored: []string{"/p/uploads/V/shard-0/chunk-0.tar.zst"},
			why:    held("s3://b/p", "/p/uploads/V/", "a release before v0.52.0 stored an upload to s3://b//p")},
		{name: "an adoption, its sync's data under /p//uploads/V/", location: "s3://b/p", origin: cost.AccrualAdopted,
			stored: []string{"/p//uploads/V/shard-0/chunk-0.tar.zst"},
			why:    held("s3://b/p", "/p//uploads/V/", "a release before v0.52.0 stored an upload to s3://b//p/")},
		{name: "an adoption, a direct upload's files under /x/y/uploads/V/", location: "s3://b/x//y", origin: cost.AccrualAdopted,
			stored: []string{"/x/y/uploads/V/files/a.txt"},
			why: held("s3://b/x//y", "/x/y/uploads/V/", "a release before v0.52.0 stored a direct upload's files for "+
				"s3://b//x//y, under the prefix with its // or . or .. collapsed")},
		{name: "an adoption, S3 denying a listing of its rooted roots", location: "s3://b/p", origin: cost.AccrualAdopted,
			denied: []string{"/p/uploads/", "/p//uploads/"}, why: deniedP},
		{name: "an adoption, one root denied, objects under the other", location: "s3://b/p", origin: cost.AccrualAdopted,
			denied: []string{"/p/uploads/"}, stored: []string{"/p//uploads/V/shard-0/chunk-0.tar.zst"},
			why: held("s3://b/p", "/p//uploads/V/", "a release before v0.52.0 stored an upload to s3://b//p/")},
		// The listing of /p/uploads/ finds V, and S3 denies the listing of
		// its root there, which looks for its first object.
		{name: "an adoption, its root found, S3 denying a listing of it", location: "s3://b/p", origin: cost.AccrualAdopted,
			stored: []string{"/p/uploads/V/shard-0/chunk-0.tar.zst"}, denied: []string{"/p/uploads/V/"},
			why: `no manifest of it is stored under "s3://b/p" to name its objects, and S3 denied listing ` +
				`"s3://b//p/uploads/V/", where a release before v0.52.0 stored an upload to s3://b//p (api error AccessDenied: ` +
				`Access Denied), so whether objects of it are stored there can't be told: reconcile counts none of its data, ` +
				`since a count without them would book them as deleted. It holds the entry until that listing succeeds: allow ` +
				`s3:ListBucket on bucket "b" for the prefix "/p/uploads/V/", or, once nothing of the upload is stored there, close ` +
				"the entry by hand with `cargoship budget entry close <project-id> --upload V --location s3://b/p --class <class> " +
				"--at <time> --note \"<why>\" --apply`"},
		{name: "an adoption, its rooted roots empty", location: "s3://b/p", origin: cost.AccrualAdopted},
		{name: "a record, its location rooted as foundLocation keeps it", location: "s3://b//p", origin: cost.AccrualFromRecord,
			stored: []string{"/p/uploads/V/shard-0/chunk-0.tar.zst"},
			why:    held("s3://b/p", "/p/uploads/V/", "a release before v0.52.0 stored an upload to s3://b//p")},
		{name: "a record, S3 denying a listing of its rooted roots", location: "s3://b/p", origin: cost.AccrualFromRecord,
			denied: []string{"/p/uploads/", "/p//uploads/"}, unlisted: true},
		{name: "a record, which a v0.52.0+ command stored under p/uploads/V/", location: "s3://b/p",
			origin: cost.AccrualFromRecord, stored: []string{"/p/uploads/V/shard-0/chunk-0.tar.zst"}, unlisted: true},
		{name: "an adoption at a bucket's root", location: "s3://b", origin: cost.AccrualAdopted, unlisted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger := reconcileStore(t)
			at := time.Now().Add(-time.Hour)
			f := &fakeBuckets{pageSize: 1, deniedPrefixes: map[string]bool{}}
			for _, k := range tc.stored {
				f.put("b", k, 10, s3types.ObjectStorageClassStandard, at)
			}
			for _, root := range tc.denied {
				f.deniedPrefixes["b/"+root] = true
			}
			recordV2136(t, tc.location)
			if tc.origin != cost.AccrualFromRecord {
				originAs2141(t, ledger, "V", tc.origin)
			}

			out, err := reconcileRun(t, f, reconcileOptions{apply: true})
			require.NoError(t, err, out)
			t.Log(out)
			rooted := slices.ContainsFunc(f.listed, func(p string) bool { return strings.HasPrefix(p, "b//") && p != "b//uploads/" })
			assert.Equal(t, !tc.unlisted, rooted, "whether V's rooted roots are listed: %v", f.listed)
			e := entryV2136(t)
			_, closed := e.ClosedAt()
			if tc.why == "" {
				assert.Regexp(t, `gone\s+"V"`, out)
				assert.True(t, closed, "nothing of V is stored, or a v0.52.0+ command stored it at p")
				return
			}
			assert.NotRegexp(t, `gone\s+"V"`, out, "V's objects under its rooted root are stored")
			assert.Contains(t, out, tc.why)
			assert.Regexp(t, `manifest_only\s+"V"`, out)
			assert.False(t, closed, "the reconcile closes none of V's entry")

			clear(f.objects)
			clear(f.deniedPrefixes)
			out, err = reconcileRun(t, f, reconcileOptions{apply: true})
			require.NoError(t, err, out)
			assert.Regexp(t, `gone\s+"V"`, out, "with none of V stored, the reconcile closes it")
			e = entryV2136(t)
			_, closed = e.ClosedAt()
			assert.True(t, closed)
		})
	}
}

// TestRecordFoundCompleted_KeepsARootedLocation pins #2141 (b) for the one
// v0.52.0+ record of data under a rooted root: recordFoundCompleted's, of a
// version a run builds on that a v0.44.0–v0.51.1 resume of a rooted state
// stored, whose final manifest's response it lost (#1934). Its manifest
// records "/p", and its data is under /p/uploads/<id>/. The entry keeps
// the location as the manifest spells it, s3://b//p, so a reconcile, once
// that manifest is removed, lists the rooted roots and holds the entry while
// they hold objects. It recorded s3://b/p, and the reconcile closed the
// entry as gone. One whose manifest records "p" keeps s3://b/p, unless it
// names a key under a rooted root of the upload (#2581 review, N2), as
// reconcile judges one (rootedKeyOf).
func TestRecordFoundCompleted_KeepsARootedLocation(t *testing.T) {
	for _, tc := range []struct {
		name, prefix string
		rooted       bool // its chunk's key is under /p/uploads/<id>/, else p/uploads/<id>/
		want         string
	}{
		{"/p", "/p", true, "s3://b//p"},
		{"/p/", "/p/", true, "s3://b//p/"},
		{"p", "p", false, "s3://b/p"},
		{"p, a key under the rooted root", "p", true, "s3://b//p"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			id := fmt.Sprintf("20261218-%016x", time.Now().UnixNano())
			key := "p/uploads/" + id + "/shard-0/chunk-0.tar.zst"
			if tc.rooted {
				key = "/" + key
			}
			m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, Bucket: "b", Prefix: tc.prefix,
				TotalChunks: 1, Chunks: []manifest.ChunkEntry{{S3Key: key, CompressedSize: 10}}}
			require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, StorageClass: "STANDARD", TotalBytes: 10,
				Settings: &resume.UploadSettings{ProjectID: "p"}}))
			t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id) })

			var warn strings.Builder
			recordFoundCompleted(context.Background(), &warn, nil, id, func() (*manifest.Manifest, error) { return m, nil },
				completedCost{region: "us-east-1", location: "s3://b/p"})
			entries := accrualEntryOf(t, id)
			require.Len(t, entries, 1, warn.String())
			assert.Equal(t, tc.want, entries[0].Location)
			assert.Equal(t, cost.AccrualFromRecord, entries[0].Origin)
			if !tc.rooted {
				return
			}

			f := &fakeBuckets{pageSize: 1}
			f.put("b", "/p/uploads/"+id+"/shard-0/chunk-0.tar.zst", 10, s3types.ObjectStorageClassStandard, time.Now().Add(-time.Hour))
			out, err := reconcileRun(t, f, reconcileOptions{apply: true})
			require.NoError(t, err, out)
			assert.NotRegexp(t, `gone\s+"`+id+`"`, out, "its data under /p/uploads/<id>/ is stored")
			assert.Regexp(t, `manifest_only\s+"`+id+`"`, out)
			e := accrualEntryOf(t, id)[0]
			_, closed := e.ClosedAt()
			assert.False(t, closed)
		})
	}
}

// TestBudgetReconcile_HoldsASplitRootedUpload pins the second gap #2141
// (b) found: an upload whose manifest is stored at s3://b/p, recording the
// prefix "/p", with its data split between p/uploads/V/ and /p/uploads/V/, as
// a v0.44.0–v0.51.1 resume of a rooted state leaves it: the chunks it made at
// the keys without the slash (splitUpload). A reconcile counted what is
// under p/uploads/V/ alone, and resized the entry down, booking the chunk
// under /p/uploads/V/ as deleted while S3 bills it, which errs low. For an
// entry the allowlist doesn't skip (rootedEntries), it lists the rooted roots
// of an upload whose manifest is stored too, and holds the entry as it is
// while they hold objects. Where S3 denies listing them, it read the
// manifest, and one that records "p" and no key under a rooted root left the
// entry as the listing has it. #2656 (maintainer decision D1): anyone who
// may PutObject under p can store one again that does, so the entry is held
// whatever the manifest records, and the hold names the grant.
func TestBudgetReconcile_HoldsASplitRootedUpload(t *testing.T) {
	const (
		own    = "p/uploads/V/shard-0/chunk-0.tar.zst"
		rooted = "/p/uploads/V/shard-0/chunk-1.tar.zst"
		lead   = `its manifest is stored under "s3://b/p", but a listing there counts none of its objects under its rooted roots, and `
		tail   = `: reconcile counts none of its data, since a count without them would book them as deleted`
	)
	heldBy := lead + `"s3://b//p/uploads/V/", where a release before v0.52.0 stored an upload to s3://b//p, holds objects` + tail
	deniedBy := lead + `S3 denied listing "s3://b//p/uploads/", where a release before v0.52.0 stored an upload to s3://b//p and ` +
		`"s3://b//p//uploads/", where a release before v0.52.0 stored an upload to s3://b//p/ (api error AccessDenied: Access ` +
		`Denied), so whether objects of it are stored there can't be told, and `
	const d1 = `its manifest doesn't tell, as anyone who may store objects under the prefix can store one again (#2656)`
	const allow = `. It holds the entry until those listings succeed: allow s3:ListBucket on bucket "b" for the prefixes ` +
		`"/p/uploads/" and "/p//uploads/"`
	manifestOf := func(prefix string, keys ...string) *manifest.Manifest {
		m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: prefix, TotalChunks: len(keys)}
		for _, k := range keys {
			m.Chunks = append(m.Chunks, manifest.ChunkEntry{S3Key: k, CompressedSize: 15})
		}
		return m
	}
	for _, tc := range []struct {
		name      string
		stored    []string           // V's data objects
		m         *manifest.Manifest // V's manifest, nil for an encrypted one
		at        string             // the root V's manifest is stored in, p/uploads/V/ for ""
		denied    bool               // S3 denies listing V's rooted roots
		why       string             // why V is held, "" for as the listing has it
		unchanged bool               // the listing agrees with V's entry
	}{
		{name: "split", stored: []string{own, rooted}, m: manifestOf("/p", own, rooted), why: heldBy},
		{name: "split, its rooted roots denied", stored: []string{own, rooted}, m: manifestOf("/p", own, rooted), denied: true,
			why: deniedBy + d1 + tail + allow},
		{name: "its rooted roots denied, an encrypted manifest", stored: []string{own, "p/uploads/V/shard-0/chunk-2.tar.zst"},
			denied: true, why: deniedBy + d1 + tail + allow},
		// The coordinator's #2581 row: a manifest that records "p" but names a
		// chunk under /p/uploads/V/ is judged by that key.
		{name: "split, its rooted roots denied, a manifest that records p", stored: []string{own, rooted},
			m: manifestOf("p", own, rooted), denied: true,
			why: deniedBy + d1 + tail + allow},
		{name: "its rooted roots denied, a manifest that records p", stored: []string{own, "p/uploads/V/shard-0/chunk-2.tar.zst"},
			m: manifestOf("p", own, "p/uploads/V/shard-0/chunk-2.tar.zst"), denied: true, why: deniedBy + d1 + tail + allow},
		// #2581 review, I1: a plaintext manifest at the twin root a writer
		// before #1012 stored a sync of s3://b/p/ in, which records "p/"
		// and names nothing under a rooted root, is read there. It was
		// reported as no manifest in plaintext, and V held on every run.
		{name: "its rooted roots denied, a manifest under p//uploads/V/ that records p/",
			stored: []string{"p//uploads/V/shard-0/chunk-0.tar.zst", "p//uploads/V/shard-0/chunk-2.tar.zst"},
			m:      manifestOf("p/", "uploads/V/shard-0/chunk-0.tar.zst", "uploads/V/shard-0/chunk-2.tar.zst"), at: "p//uploads/V/",
			denied: true, why: deniedBy + d1 + tail + allow},
		{name: "moved back from the rooted prefix", stored: []string{own, "p/uploads/V/shard-0/chunk-2.tar.zst"},
			m: manifestOf("/p", own, "p/uploads/V/shard-0/chunk-2.tar.zst"), unchanged: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger := reconcileStore(t)
			f := &fakeBuckets{pageSize: 1, deniedPrefixes: map[string]bool{}}
			for _, k := range tc.stored {
				f.put("b", k, 15, s3types.ObjectStorageClassStandard, time.Now().Add(-48*time.Hour))
			}
			at := cmp.Or(tc.at, "p/uploads/V/")
			if tc.m != nil {
				storeManifest2095(t, f, at+"manifest.json.gz", tc.m)
			} else {
				storeBody2095(f, at+"manifest.encrypted.json.gz", []byte("an encrypted manifest"))
			}
			if tc.denied {
				f.deniedUnder = []string{"b//"} // a policy whose s3:ListBucket covers only p/*
			}
			recordV2136(t, "s3://b/p")
			originAs2141(t, ledger, "V", cost.AccrualAdopted)

			out, err := reconcileRun(t, f, reconcileOptions{apply: true})
			require.NoError(t, err, out)
			t.Log(out)
			e := entryV2136(t)
			if tc.why == "" {
				assert.NotContains(t, out, "manifest_only")
				assert.Empty(t, e.Closes, "the listing has all of V")
				assert.Equal(t, tc.unchanged, strings.Contains(out, "Unchanged: 1 entries agree"), out)
				return
			}
			assert.Contains(t, out, tc.why)
			assert.Regexp(t, `manifest_only\s+"V"`, out)
			assert.NotContains(t, out, "resized", "V's objects under its rooted root are stored")
			assert.Empty(t, e.Closes, "the reconcile books none of V as deleted")
			assert.Equal(t, int64(2), e.Objects)
			if tc.denied {
				return
			}

			removeObjects(f, "b", []string{rooted})
			out, err = reconcileRun(t, f, reconcileOptions{apply: true})
			require.NoError(t, err, out)
			assert.NotContains(t, out, "manifest_only", "with nothing under its rooted roots, the listing counts V")
			assert.Regexp(t, `resized\s+"V"`, out, "the chunk under /p/uploads/V/ is gone")
		})
	}
}

// recordAt2141 records upload id at location for project p, 30 B in 2
// objects of STANDARD, as `upload` does (recordV2136).
func recordAt2141(t *testing.T, id, location string) {
	t.Helper()
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), id, []cost.ClassUsage{{
		StorageClass: cargoconfig.StorageClassStandard, SizeBytes: 30, StoredBytes: 30, Objects: 2,
		Location: location}}, "us-east-1", id, "p", nil))
}

// rootedListings2141 is how many of f's listings were of a prefix that
// starts with "/" (a rooted uploads prefix, or a rooted root), but the
// legacy uploads prefix of a bucket's root.
func rootedListings2141(f *fakeBuckets) int {
	n := 0
	for _, p := range f.listed {
		if strings.HasPrefix(p, "b//") && p != "b//uploads/" {
			n++
		}
	}
	return n
}

// TestBudgetReconcile_ARecordAClassChangeReopenedIsntListed pins #2581's
// review, I2, with its probe. A lifecycle transition is enough to close the
// record of a v0.52.0+ upload (class_closed) and open a reconcile's entry of
// the same data (class_opened). The allowlist looked only at open entries,
// so from then on each run listed the upload's rooted roots, and under a
// role whose s3:ListBucket covers only p/*, with an encrypted manifest, held
// it unmeasured on every run, which errs high. The closed record says it
// was stored under p, so it isn't listed.
func TestBudgetReconcile_ARecordAClassChangeReopenedIsntListed(t *testing.T) {
	reconcileStore(t)
	f := &fakeBuckets{pageSize: 1}
	for _, k := range []string{"p/uploads/V/shard-0/chunk-0.tar.zst", "p/uploads/V/shard-0/chunk-1.tar.zst"} {
		f.put("b", k, 15, s3types.ObjectStorageClassGlacierIr, time.Now().Add(-48*time.Hour))
	}
	storeBody2095(f, "p/uploads/V/manifest.encrypted.json.gz", []byte("an encrypted manifest"))
	recordV2136(t, "s3://b/p")

	out, err := reconcileRun(t, f, reconcileOptions{apply: true})
	require.NoError(t, err, out)
	t.Log(out)
	var open, closed []cost.AccrualOrigin
	for _, e := range accrualEntryOf(t, "V") {
		if _, done := e.ClosedAt(); done {
			closed = append(closed, e.Origin)
		} else {
			open = append(open, e.Origin)
		}
	}
	require.Equal(t, []cost.AccrualOrigin{cost.AccrualFromRecord}, closed, "the class change closes the record")
	require.Equal(t, []cost.AccrualOrigin{cost.AccrualReconciled}, open, "and opens a reconcile's entry")
	assert.Zero(t, rootedListings2141(f), "a record's upload: %v", f.listed)

	f.deniedUnder = []string{"b//"} // a policy whose s3:ListBucket covers only p/*
	for run := range 2 {
		f.listed = nil
		out, err = reconcileRun(t, f, reconcileOptions{apply: true})
		require.NoError(t, err, out)
		assert.NotRegexp(t, `manifest_only\s+"V"`, out, "run %d", run)
		assert.Zero(t, rootedListings2141(f), "run %d: the closed record says V was stored under p: %v", run, f.listed)
	}
}

// settledRecord2587 stores V at s3://b/p in f, its chunks of class, its
// manifest encrypted, as #2581's review, round 2 (R2-I1), probed it with
// GLACIER_IR: a
// reconcile's class change closes V's record and opens its own entry, and a
// save three months on settles the record away. It returns the budget
// store's accrual ledger.
func settledRecord2587(t *testing.T, f *fakeBuckets, class s3types.ObjectStorageClass) string {
	t.Helper()
	ledger := reconcileStore(t)
	for _, k := range []string{"p/uploads/V/shard-0/chunk-0.tar.zst", "p/uploads/V/shard-0/chunk-1.tar.zst"} {
		f.put("b", k, 15, class, time.Now().Add(-48*time.Hour))
	}
	storeBody2095(f, "p/uploads/V/manifest.encrypted.json.gz", []byte("an encrypted manifest"))
	recordV2136(t, "s3://b/p")
	out, err := reconcileRun(t, f, reconcileOptions{apply: true})
	require.NoError(t, err, out)

	backdate2141(t, ledger, 90*24*time.Hour)
	recordAt2141(t, "W", "s3://b/p") // a save, which settles
	var origins []cost.AccrualOrigin
	for _, e := range accrualEntryOf(t, "V") {
		_, closed := e.ClosedAt()
		require.False(t, closed, "settlement drops the closed record")
		origins = append(origins, e.Origin)
	}
	require.Equal(t, []cost.AccrualOrigin{cost.AccrualReconciled}, origins, "only the reconcile's entry is left")
	return ledger
}

// accrualRecorded2587 is the dropped records the budget store's accrual
// ledger keeps, of every project (cost.AccrualDigest.Recorded).
func accrualRecorded2587(t *testing.T) []cost.AccrualRecorded {
	t.Helper()
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	var out []cost.AccrualRecorded
	for _, d := range mgr.AccrualLedger().Digests {
		out = append(out, d.Recorded...)
	}
	return out
}

// TestBudgetReconcile_ASettledRecordsUploadIsntListed pins #2587, the
// residual #2581's review, round 2, found (R2-I1), with its probe.
// Settlement drops a record a class change closed, a month or more after
// the close, and nothing links the reconcile's entry the change opened to
// the record. So the upload was listed again, and under a role whose
// s3:ListBucket covers only p/*, with a manifest that can't be read in
// plaintext, held as manifest_only on every run, naming the grant, which
// errs high. The project's digest keeps the dropped record's upload and
// location now, which says V was stored under p as the record did, so it
// isn't listed, denied or not, on any run.
func TestBudgetReconcile_ASettledRecordsUploadIsntListed(t *testing.T) {
	for _, denied := range []bool{false, true} {
		t.Run(fmt.Sprintf("denied=%v", denied), func(t *testing.T) {
			f := &fakeBuckets{pageSize: 1}
			settledRecord2587(t, f, s3types.ObjectStorageClassGlacierIr)
			require.Equal(t, []cost.AccrualRecorded{{UploadID: "V", Location: "s3://b/p"}}, accrualRecorded2587(t),
				"V's digest keeps its record's upload and location")
			if denied {
				f.deniedUnder = []string{"b//"}
			}
			for run := range 2 {
				f.listed = nil
				out, err := reconcileRun(t, f, reconcileOptions{apply: true})
				require.NoError(t, err, out)
				assert.NotRegexp(t, `manifest_only\s+"V"`, out, "run %d", run)
				assert.Zero(t, rootedListings2141(f), "run %d: the dropped record says V was stored under p: %v", run, f.listed)
			}
			assert.Equal(t, []cost.AccrualRecorded{{UploadID: "V", Location: "s3://b/p"}}, accrualRecorded2587(t),
				"while V's entry is open")
		})
	}
}

// digest053 is v0.53.0's cost.AccrualDigest, which has no Recorded.
type digest053 struct {
	SettledThrough time.Time                   `json:"settled_through"`
	Days           map[string]cost.AccrualCost `json:"days,omitempty"`
	Dropped        []cost.AccrualDropped       `json:"dropped,omitempty"`
	Carried        cost.AccrualSeen            `json:"carried,omitzero"`
	CarriedPeak    cost.AccrualSeen            `json:"carried_peak,omitzero"`
}

// save053 writes ledger, a local store's accrual ledger, again as a save by
// v0.53.0 does: of format 1, which it reads, each digest through its own
// AccrualDigest. Its S3 store writes every shard so, but one it finds
// unchanged.
func save053(t *testing.T, ledger string) {
	t.Helper()
	var doc map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(fileBytes(t, ledger), &doc))
	var format int
	require.NoError(t, json.Unmarshal(doc["format"], &format))
	require.Equal(t, 1, format, "a ledger v0.53.0 reads")
	var digests map[string]digest053
	require.NoError(t, json.Unmarshal(doc["digests"], &digests))
	raw, err := json.Marshal(digests)
	require.NoError(t, err)
	doc["digests"] = raw
	data, err := json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(ledger, data, 0o600))
}

// TestBudgetReconcile_AV053SaveGivesTheHoldAgain pins what #2587 leaves to a
// store v0.53.0 shares. The format stays 1, since a binary that doesn't know
// a digest's dropped records errs high without them: its save writes every
// digest again without them, and from then on the upload is listed again,
// and held under the denial as before #2587, naming the grant, on every
// run. It is never closed, and the records don't come back. (GLACIER, as
// GLACIER_IR's small objects make the ledger format 2, which v0.53.0
// refuses, and doesn't save.)
func TestBudgetReconcile_AV053SaveGivesTheHoldAgain(t *testing.T) {
	f := &fakeBuckets{pageSize: 1}
	ledger := settledRecord2587(t, f, s3types.ObjectStorageClassGlacier)
	require.NotEmpty(t, accrualRecorded2587(t))
	save053(t, ledger)
	require.Empty(t, accrualRecorded2587(t), "v0.53.0's save drops them")

	f.deniedUnder = []string{"b//"}
	for run := range 2 {
		f.listed = nil
		out, err := reconcileRun(t, f, reconcileOptions{apply: true})
		require.NoError(t, err, out)
		assert.Equal(t, 2, rootedListings2141(f), "run %d: the upload is listed again: %v", run, f.listed)
		assert.Regexp(t, `manifest_only\s+"V"`, out, "run %d", run)
		assert.Contains(t, out, `allow s3:ListBucket on bucket "b" for the prefixes "/p/uploads/" and "/p//uploads/"`,
			"run %d: the hold names the grant", run)
	}
	var origins []cost.AccrualOrigin
	for _, e := range accrualEntryOf(t, "V") {
		_, closed := e.ClosedAt()
		require.False(t, closed, "the hold closes nothing")
		origins = append(origins, e.Origin)
	}
	assert.Equal(t, []cost.AccrualOrigin{cost.AccrualReconciled}, origins)
	assert.Empty(t, accrualRecorded2587(t))
}

// backdate2141 moves every time in ledger, the budget store's accrual
// ledger, by d into the past, as if what it records happened then.
func backdate2141(t *testing.T, ledger string, d time.Duration) {
	t.Helper()
	var doc any
	require.NoError(t, json.Unmarshal(fileBytes(t, ledger), &doc))
	var shift func(v any) any
	shift = func(v any) any {
		switch x := v.(type) {
		case map[string]any:
			for k, y := range x {
				x[k] = shift(y)
			}
		case []any:
			for i, y := range x {
				x[i] = shift(y)
			}
		case string:
			if at, err := time.Parse(time.RFC3339Nano, x); err == nil {
				return at.Add(-d).Format(time.RFC3339Nano)
			}
		}
		return v
	}
	data, err := json.Marshal(shift(doc))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(ledger, data, 0o600))
}

// TestBudgetReconcile_ListsEachRootedUploadsPrefixOnce pins #2581's review,
// I3, with its probe: 40 adopted uploads at s3://b/p, none of whose data is
// left. Each run listed each one's rooted roots, one after another, 80 LISTs
// beside the location's 2, and 2 more per upload on every run, however the
// roles' grants stood. It lists each rooted uploads prefix once now, with
// Delimiter "/", so 2 for any number of uploads but a page per 1,000 under
// one, and under a role S3 denies them, 2 denied LISTs hold all 40.
func TestBudgetReconcile_ListsEachRootedUploadsPrefixOnce(t *testing.T) {
	for _, denied := range []bool{false, true} {
		t.Run(fmt.Sprintf("denied=%v", denied), func(t *testing.T) {
			ledger := reconcileStore(t)
			ids := make([]string, 40)
			for i := range ids {
				ids[i] = fmt.Sprintf("U%02d", i)
				recordAt2141(t, ids[i], "s3://b/p")
				originAs2141(t, ledger, ids[i], cost.AccrualAdopted)
			}
			f := &fakeBuckets{pageSize: 1000}
			if denied {
				f.deniedUnder = []string{"b//"}
			}

			out, err := reconcileRun(t, f, reconcileOptions{apply: true})
			require.NoError(t, err, out)
			t.Logf("%d requests: %v", len(f.listed)+len(f.got), f.listed)
			assert.Equal(t, 2, rootedListings2141(f), "/p/uploads/ and /p//uploads/, once each")
			assert.Len(t, f.listed, 4, "and the location's p/uploads/ and p//uploads/")
			assert.Empty(t, f.got, "no manifest is stored to read")
			for _, id := range ids {
				if denied {
					assert.Regexp(t, `manifest_only\s+"`+id+`"`, out)
				} else {
					assert.Regexp(t, `gone\s+"`+id+`"`, out)
				}
			}
		})
	}
}

// TestBudgetReconcile_HoldsAnyUploadWithObjectsUnderARootedRootListed pins
// what a listing of a rooted uploads prefix (holdRootedRoots), made for an
// upload that may have data there, finds of another: W, whose record names
// it stored under p, with objects under /p/uploads/W/. By their ID those
// objects are W's, so W is held too, whatever its entries' origins. The
// record a release before this one made of a version found stored, whose
// manifest records "/p" (#1934), kept the location s3://b/p, so this is
// where it is told apart.
func TestBudgetReconcile_HoldsAnyUploadWithObjectsUnderARootedRootListed(t *testing.T) {
	ledger := reconcileStore(t)
	recordAt2141(t, "V", "s3://b/p")
	originAs2141(t, ledger, "V", cost.AccrualAdopted)
	recordAt2141(t, "W", "s3://b/p")
	f := &fakeBuckets{pageSize: 1}
	f.put("b", "/p/uploads/W/shard-0/chunk-0.tar.zst", 10, s3types.ObjectStorageClassStandard, time.Now().Add(-time.Hour))

	out, err := reconcileRun(t, f, reconcileOptions{apply: true})
	require.NoError(t, err, out)
	t.Log(out)
	assert.Regexp(t, `gone\s+"V"`, out, "nothing of V is stored")
	assert.Regexp(t, `manifest_only\s+"W"`, out)
	assert.Contains(t, out, `no manifest of it is stored under "s3://b/p" to name its objects, and "s3://b//p/uploads/W/", `+
		`where a release before v0.52.0 stored an upload to s3://b//p, holds objects`+rootedCounts)
	w := accrualEntryOf(t, "W")
	require.Len(t, w, 1)
	_, closed := w[0].ClosedAt()
	assert.False(t, closed, "W's objects under its rooted root are stored")
}
