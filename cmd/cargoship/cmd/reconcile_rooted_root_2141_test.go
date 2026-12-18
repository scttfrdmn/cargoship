package cmd

import (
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
// rooted roots of an upload only when every entry of it open at the location
// is the record of a storing command (record) or of `balance --execute`
// (rebalance), neither of which stores under a rooted root since v0.52.0,
// and none keeps a rooted location, as the record of a version found stored
// does for one whose manifest records "/p" (foundLocation). Every other
// origin lists them: an adoption, a reconcile's, a change by hand, carried
// totals, and one this build doesn't know.
func TestRootedEntries(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	entry := func(upload, location string, origin cost.AccrualOrigin, closed bool) cost.AccrualEntry {
		e := cost.AccrualEntry{ID: upload + "-" + string(origin) + location, Project: "p", UploadID: upload, Location: location,
			Class: cargoconfig.StorageClassStandard, RawBytes: 10, Start: start, AccrueFrom: start, Origin: origin}
		if closed {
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
		{"a rebalance", []cost.AccrualEntry{entry("V", "s3://b/p", cost.AccrualRebalanced, false)}, false},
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
	const deniedP = `no manifest of it is stored under "s3://b/p" to name its objects, and S3 denied listing ` +
		`"s3://b//p/uploads/V/", where a release before v0.52.0 stored an upload to s3://b//p (api error AccessDenied: ` +
		`Access Denied), so whether objects of it are stored there can't be told: reconcile counts none of its data, since a ` +
		`count without them would book them as deleted. It holds the entry until that listing succeeds: allow s3:ListBucket on ` +
		`bucket "b" for the prefix "/p/uploads/V/", or, once nothing of the upload is stored there, close the entry by hand ` +
		"with `cargoship budget entry close <project-id> --upload V --location s3://b/p --class <class> --at <time> --apply`"
	held := func(location, root, where string) string {
		return fmt.Sprintf(`no manifest of it is stored under %q to name its objects, and %q, where %s, holds objects: reconcile `+
			`counts none of its data, since a count without them would book them as deleted`, location, "s3://b/"+root, where)
	}
	for _, tc := range []struct {
		name     string
		location string // V's entry's, as recorded
		origin   cost.AccrualOrigin
		stored   []string // V's objects under its rooted roots
		denied   []string // the rooted roots S3 denies listing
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
			denied: []string{"/p/uploads/V/", "/p//uploads/V/"}, why: deniedP},
		{name: "an adoption, one root denied, objects under the other", location: "s3://b/p", origin: cost.AccrualAdopted,
			denied: []string{"/p/uploads/V/"}, stored: []string{"/p//uploads/V/shard-0/chunk-0.tar.zst"},
			why: held("s3://b/p", "/p//uploads/V/", "a release before v0.52.0 stored an upload to s3://b//p/")},
		{name: "an adoption, its rooted roots empty", location: "s3://b/p", origin: cost.AccrualAdopted},
		{name: "a record, its location rooted as foundLocation keeps it", location: "s3://b//p", origin: cost.AccrualFromRecord,
			stored: []string{"/p/uploads/V/shard-0/chunk-0.tar.zst"},
			why:    held("s3://b/p", "/p/uploads/V/", "a release before v0.52.0 stored an upload to s3://b//p")},
		{name: "a record, S3 denying a listing of its rooted roots", location: "s3://b/p", origin: cost.AccrualFromRecord,
			denied: []string{"/p/uploads/V/", "/p//uploads/V/"}, unlisted: true},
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
			rooted := slices.ContainsFunc(f.listed, func(p string) bool { return strings.HasPrefix(p, "b//") && strings.HasSuffix(p, "/V/") })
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
// entry as gone. One whose manifest records "p" keeps s3://b/p.
func TestRecordFoundCompleted_KeepsARootedLocation(t *testing.T) {
	for _, tc := range []struct{ prefix, want string }{
		{"/p", "s3://b//p"},
		{"/p/", "s3://b//p/"},
		{"p", "s3://b/p"},
	} {
		t.Run(tc.prefix, func(t *testing.T) {
			reconcileStore(t)
			id := fmt.Sprintf("20261218-%016x", time.Now().UnixNano())
			m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, Bucket: "b", Prefix: tc.prefix,
				TotalChunks: 1, Chunks: []manifest.ChunkEntry{{S3Key: "/p/uploads/" + id + "/shard-0/chunk-0.tar.zst",
					CompressedSize: 10}}}
			require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, StorageClass: "STANDARD", TotalBytes: 10,
				Settings: &resume.UploadSettings{ProjectID: "p"}}))
			t.Cleanup(func() { _ = resume.DeleteState(id) })

			var warn strings.Builder
			recordFoundCompleted(context.Background(), &warn, nil, id, func() (*manifest.Manifest, error) { return m, nil },
				completedCost{region: "us-east-1", location: "s3://b/p"})
			entries := accrualEntryOf(t, id)
			require.Len(t, entries, 1, warn.String())
			assert.Equal(t, tc.want, entries[0].Location)
			assert.Equal(t, cost.AccrualFromRecord, entries[0].Origin)
			if tc.prefix == "p" {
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
// while they hold objects. Where S3 denies listing them, it reads the
// manifest: one that records "/p", or can't be read, holds the entry, and
// one that records "p", as every upload's since v0.44.0 does, leaves it as
// the listing has it, so a role whose s3:ListBucket covers only p/* isn't
// left with every adopted entry held.
func TestBudgetReconcile_HoldsASplitRootedUpload(t *testing.T) {
	const (
		own    = "p/uploads/V/shard-0/chunk-0.tar.zst"
		rooted = "/p/uploads/V/shard-0/chunk-1.tar.zst"
		lead   = `its manifest is stored under "s3://b/p", but a listing there counts none of its objects under its rooted roots, and `
		tail   = `: reconcile counts none of its data, since a count without them would book them as deleted`
	)
	heldBy := lead + `"s3://b//p/uploads/V/", where a release before v0.52.0 stored an upload to s3://b//p, holds objects` + tail
	deniedBy := lead + `S3 denied listing "s3://b//p/uploads/V/", where a release before v0.52.0 stored an upload to s3://b//p ` +
		`(api error AccessDenied: Access Denied), so whether objects of it are stored there can't be told, and `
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
		m         *manifest.Manifest // V's manifest at p/uploads/V/, nil for an encrypted one
		denied    bool               // S3 denies listing V's rooted roots
		why       string             // why V is held, "" for as the listing has it
		unchanged bool               // the listing agrees with V's entry
	}{
		{name: "split", stored: []string{own, rooted}, m: manifestOf("/p", own, rooted), why: heldBy},
		{name: "split, its rooted roots denied", stored: []string{own, rooted}, m: manifestOf("/p", own, rooted), denied: true,
			why: deniedBy + `its manifest records the prefix "/p"` + tail},
		{name: "its rooted roots denied, an encrypted manifest", stored: []string{own, "p/uploads/V/shard-0/chunk-2.tar.zst"},
			denied: true, why: deniedBy + `whether its manifest records the prefix "/p" can't be told: no manifest of it in plaintext ` +
				`is stored under "s3://b/p"` + tail},
		// The coordinator's #2581 row: a manifest that records "p" but names a
		// chunk under /p/uploads/V/ is judged by that key.
		{name: "split, its rooted roots denied, a manifest that records p", stored: []string{own, rooted},
			m: manifestOf("p", own, rooted), denied: true,
			why: deniedBy + `its manifest records an object at "s3://b//p/uploads/V/shard-0/chunk-1.tar.zst", under its rooted roots` +
				tail},
		{name: "its rooted roots denied, a manifest that records p", stored: []string{own, "p/uploads/V/shard-0/chunk-2.tar.zst"},
			m: manifestOf("p", own, "p/uploads/V/shard-0/chunk-2.tar.zst"), denied: true, unchanged: true},
		{name: "moved back from the rooted prefix", stored: []string{own, "p/uploads/V/shard-0/chunk-2.tar.zst"},
			m: manifestOf("/p", own, "p/uploads/V/shard-0/chunk-2.tar.zst"), unchanged: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger := reconcileStore(t)
			at := time.Now().Add(-48 * time.Hour)
			f := &fakeBuckets{pageSize: 1, deniedPrefixes: map[string]bool{}}
			for _, k := range tc.stored {
				f.put("b", k, 15, s3types.ObjectStorageClassStandard, at)
			}
			if tc.m != nil {
				storeManifest2095(t, f, "p/uploads/V/manifest.json.gz", tc.m)
			} else {
				storeBody2095(f, "p/uploads/V/manifest.encrypted.json.gz", []byte("an encrypted manifest"))
			}
			if tc.denied {
				f.deniedPrefixes["b//p/uploads/V/"], f.deniedPrefixes["b//p//uploads/V/"] = true, true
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
