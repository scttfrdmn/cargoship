//go:build integration

package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestBudgetReconcile_HoldsARootedUploadWhoseManifestIsGone pins #2141 (b)
// against the emulator, in a versioned bucket, which the emulator needed
// before v0.136.0 to keep "/k" and "k" apart (#2142); it keeps them apart in
// any bucket now, as S3 does. Upload V's manifest at p/uploads/<id>/ records
// "/p", and its data is under /p/uploads/<id>/, as a v0.44.0–v0.51.1 resume of
// a state a release before v0.44.0 saved for s3://b//p leaves it (rootUpload).
// The manifest is then removed by hand. A reconcile of s3://b/p found nothing
// of V there, and closed its entry as gone while S3 bills its data, which errs
// low. For an entry adopted from a release before v0.52.0's record, it lists
// V's rooted roots now, and holds the entry while they hold objects, or while
// S3 denies listing them, as it denies a role whose policy covers only p/*,
// saying what to do. A record of a v0.52.0+ storing command, which stores
// nothing there, closes as gone, with no rooted root listed, and so does an
// adoption once nothing is under its rooted roots.
func TestBudgetReconcile_HoldsARootedUploadWhoseManifestIsGone(t *testing.T) {
	for _, tc := range []struct {
		name    string
		origin  cost.AccrualOrigin
		denied  bool // S3 denies a listing of a prefix that starts with "/"
		emptied bool // V's objects under /p/uploads/<id>/ are deleted
		held    bool
	}{
		{name: "an adoption, its data under /p/uploads/<id>/", origin: cost.AccrualAdopted, held: true},
		{name: "an adoption, by a role S3 denies a listing of /p/", origin: cost.AccrualAdopted, denied: true, held: true},
		{name: "a record, by a role S3 denies a listing of /p/", origin: cost.AccrualFromRecord, denied: true},
		{name: "an adoption, nothing under /p/uploads/<id>/", origin: cost.AccrualAdopted, emptied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			deletionStore(t)
			ledger := filepath.Join(filepath.Dir(os.Getenv("CARGOSHIP_BUDGET_STORE")), "budgets.accrual.json")
			prefix := fmt.Sprintf("reconcile-rooted-2141-%d", time.Now().UnixNano())
			src := writeSourceTree(t, map[string]string{"a.txt": strings.Repeat("a", 64<<10), "b/c.txt": strings.Repeat("c", 32<<10)})
			id := e.uploadedIDWith(t, src, prefix, "--project", "p")
			require.Len(t, openEntriesOf(t, id), 1)
			rooted := e.rootUpload(t, prefix, id)
			e.deleteKeys(t, e.keysUnder(t, prefix, id)...) // its manifest, removed by hand
			require.Empty(t, e.keysUnder(t, prefix, id))
			if tc.origin != cost.AccrualFromRecord {
				originAs2141(t, ledger, id, tc.origin)
			}
			if tc.emptied {
				e.deleteKeys(t, rooted...)
			}
			var refused *atomic.Int64
			if tc.denied {
				refused = rootedListEndpoint2141(t)
			}
			root := "s3://" + e.bucket + "//" + prefix + "/uploads/" + id + "/"

			out, err := reconcileCLI(t, "p", "--apply")
			require.NoError(t, err, out)
			t.Log(out)
			if !tc.held {
				assert.Regexp(t, `gone\s+"`+id+`"`, out)
				assert.Empty(t, openEntriesOf(t, id), "nothing of %s is stored under the roots its entry stands for", id)
				if refused != nil {
					assert.Zero(t, refused.Load(), "a v0.52.0+ record's rooted roots aren't listed")
				}
				return
			}
			assert.NotRegexp(t, `gone\s+"`+id+`"`, out, "its data under its rooted root is stored")
			assert.Regexp(t, `manifest_only\s+"`+id+`"`, out)
			assert.Len(t, openEntriesOf(t, id), 1, "the reconcile closes none of its entry")
			if tc.denied {
				// #2581 review: each rooted uploads prefix is listed once, and
				// each S3 denies is named (N1); the close by hand takes --note
				// (I4).
				assert.Equal(t, int64(2), refused.Load(), "/p/uploads/ and /p//uploads/, once each")
				assert.Contains(t, out, fmt.Sprintf("S3 denied listing %q, where a release before v0.52.0 stored an upload to "+
					"s3://%s//%s and %q, where a release before v0.52.0 stored an upload to s3://%s//%s/ (",
					"s3://"+e.bucket+"//"+prefix+"/uploads/", e.bucket, prefix, "s3://"+e.bucket+"//"+prefix+"//uploads/", e.bucket,
					prefix))
				assert.Contains(t, out, fmt.Sprintf("allow s3:ListBucket on bucket %q for the prefixes %q and %q", e.bucket,
					"/"+prefix+"/uploads/", "/"+prefix+"//uploads/"))
				assert.Contains(t, out, "`cargoship budget entry close <project-id> --upload "+id+" --location s3://"+e.bucket+"/"+
					prefix+" --class <class> --at <time> --note \"<why>\" --apply`")
				return
			}
			assert.Contains(t, out, fmt.Sprintf("%q, where a release before v0.52.0 stored an upload to s3://%s//%s, holds objects",
				root, e.bucket, prefix))

			e.deleteKeys(t, rooted...)
			out, err = reconcileCLI(t, "p", "--apply")
			require.NoError(t, err, out)
			assert.Regexp(t, `gone\s+"`+id+`"`, out, "with none of it stored, the reconcile closes it")
			assert.Empty(t, openEntriesOf(t, id))
		})
	}
}

// TestBudgetReconcile_HoldsASplitRootedUploadEmulator pins the second gap #2141 (b)
// found, against the emulator: upload V's manifest at p/uploads/<id>/
// records "/p", and its data is split, one chunk under /p/uploads/<id>/ and
// the rest under p/uploads/<id>/, as a v0.44.0–v0.51.1 resume of a rooted
// state leaves it (splitUpload). A reconcile of s3://b/p counted the chunks
// under p/uploads/<id>/ alone, and resized V's adopted entry down, booking
// the one under /p/uploads/<id>/ as deleted while S3 bills it, which errs
// low. It holds the entry as it is now, while that root holds objects, and
// while S3 denies listing it, whatever the manifest records (#2656, D1).
func TestBudgetReconcile_HoldsASplitRootedUploadEmulator(t *testing.T) {
	for _, denied := range []bool{false, true} {
		t.Run(fmt.Sprintf("denied=%v", denied), func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			deletionStore(t)
			ledger := filepath.Join(filepath.Dir(os.Getenv("CARGOSHIP_BUDGET_STORE")), "budgets.accrual.json")
			prefix := fmt.Sprintf("reconcile-split-2141-%d", time.Now().UnixNano())
			id := e.uploadedIDWith(t, interruptedSource(t), prefix, "--project", "p") // over several shards: several chunks
			entries := openEntriesOf(t, id)
			require.Len(t, entries, 1)
			var before cost.AccrualEntry
			for _, en := range entries {
				before = en
			}
			e.splitUpload(t, prefix, id)
			rooted := e.keys(t, "/"+prefix+"/uploads/"+id)
			require.Len(t, rooted, 1)
			originAs2141(t, ledger, id, cost.AccrualAdopted)
			if denied {
				rootedListEndpoint2141(t)
			}

			out, err := reconcileCLI(t, "p", "--apply")
			require.NoError(t, err, out)
			t.Log(out)
			assert.NotRegexp(t, `resized\s+"`+id+`"`, out, "the chunk under its rooted root is stored")
			assert.Regexp(t, `manifest_only\s+"`+id+`"`, out)
			root := "s3://" + e.bucket + "//" + prefix + "/uploads/" + id + "/"
			if denied {
				assert.Contains(t, out, fmt.Sprintf("S3 denied listing %q", "s3://"+e.bucket+"//"+prefix+"/uploads/"))
				// #2656 (D1): held whatever its manifest records.
				assert.Contains(t, out, "its manifest doesn't tell, as anyone who may store objects under the prefix can store one again")
			} else {
				assert.Contains(t, out, fmt.Sprintf("its manifest is stored under %q, but a listing there counts none of its objects "+
					"under its rooted roots, and %q, where a release before v0.52.0 stored an upload to s3://%s//%s, holds objects",
					"s3://"+e.bucket+"/"+prefix, root, e.bucket, prefix))
			}
			after := accrualEntryOf(t, id)
			require.Len(t, after, 1)
			assert.Empty(t, after[0].Closes, "none of it is booked as deleted")
			assert.Equal(t, []int64{before.RawBytes, before.StoredBytes, before.Objects},
				[]int64{after[0].RawBytes, after[0].StoredBytes, after[0].Objects}, "the entry is held as it is")
		})
	}
}
