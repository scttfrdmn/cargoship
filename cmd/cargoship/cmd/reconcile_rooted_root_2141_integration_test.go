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
// against the emulator, in a versioned bucket, which keeps "/k" and "k"
// apart (#2142). Upload V's manifest at p/uploads/<id>/ records "/p", and
// its data is under /p/uploads/<id>/, as a v0.44.0–v0.51.1 resume of a state
// a release before v0.44.0 saved for s3://b//p leaves it (rootUpload). The
// manifest is then removed by hand. A reconcile of s3://b/p found nothing of
// V there, and closed its entry as gone while S3 bills its data, which errs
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
				assert.Positive(t, refused.Load())
				assert.Contains(t, out, fmt.Sprintf("S3 denied listing %q, where a release before v0.52.0 stored an upload to "+
					"s3://%s//%s (", root, e.bucket, prefix))
				assert.Contains(t, out, fmt.Sprintf("allow s3:ListBucket on bucket %q for the prefix %q", e.bucket,
					"/"+prefix+"/uploads/"+id+"/"))
				assert.Contains(t, out, "`cargoship budget entry close <project-id> --upload "+id+" --location s3://"+e.bucket+"/"+
					prefix+" --class <class> --at <time> --apply`")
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
