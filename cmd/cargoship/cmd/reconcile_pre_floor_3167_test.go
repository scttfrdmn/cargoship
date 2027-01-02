package cmd

import (
	"bytes"
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// TestBudgetReconcile_HoldsTheEntriesBesideAnUploadStoredInARemovedLayout
// pins the budget side of #3167, the minimal edit approved on the issue. A
// release before v0.58.0 stored V's objects where no release since lists
// them, p//uploads/V/ or /p/uploads/V/, and the budget store, which the
// format floor doesn't mark, still holds V's entry at s3://b/p. A reconcile
// lists p/uploads/ alone, finds nothing of V, and would close the entry as
// gone, booking what S3 still bills as deleted. While a removed tree of the
// location holds an object, or S3 denies the look in one, every entry open
// there is held, none counted, with the floor's refusal of what it found or
// the grant the look needs; with none, V is gone as before.
func TestBudgetReconcile_HoldsTheEntriesBesideAnUploadStoredInARemovedLayout(t *testing.T) {
	at := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name        string
		stored      []string
		deniedUnder []string
		held        []string // what the reason says, nil for gone
	}{
		{name: "nothing there"},
		{name: "V's files where a writer before #1012 stored them", stored: []string{"p//uploads/V/files/a.txt"},
			held: []string{floor.Message, "s3://b/p//uploads/V/files/a.txt"}},
		{name: "V's files where a release before v0.44.0 stored them", stored: []string{"/p/uploads/V/files/a.txt"},
			held: []string{floor.Message, "s3://b//p/uploads/V/files/a.txt"}},
		{name: "another upload's where its sync stored them", stored: []string{"/p//uploads/W/manifest.json.gz"},
			held: []string{floor.Message, "s3://b//p//uploads/W/manifest.json.gz"}},
		{name: "a look S3 denies", deniedUnder: []string{"b//"},
			held: []string{"couldn't be checked: S3 denied the listing", "Allow s3:ListBucket on s3://b for the prefixes " +
				"/p/uploads/ and /p//uploads/"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			f := &fakeBuckets{pageSize: 100, deniedUnder: tc.deniedUnder}
			for _, k := range tc.stored {
				f.put("b", k, 10, s3types.ObjectStorageClassStandard, at)
			}
			recordV2136(t, "s3://b/p")
			var stderr bytes.Buffer
			out, err := reconcileRun(t, f, reconcileOptions{apply: true, stderr: &stderr})
			require.NoError(t, err, out)
			t.Log(out, stderr.String())
			e := entryV2136(t)
			if tc.held == nil {
				assert.Regexp(t, `gone\s+"V"`, out)
				_, closed := e.ClosedAt()
				assert.True(t, closed, "V is gone")
				assert.Empty(t, stderr.String())
				return
			}
			assert.Regexp(t, `manifest_only\s+"V"`, out)
			assert.Empty(t, e.Closes, "none of V's entry is closed")
			for _, s := range tc.held {
				assert.Contains(t, out, s)
				assert.Contains(t, stderr.String(), s)
			}
			assert.Contains(t, stderr.String(), `the entries of the 1 upload open at "s3://b/p" stay open as they are`)
		})
	}
}
