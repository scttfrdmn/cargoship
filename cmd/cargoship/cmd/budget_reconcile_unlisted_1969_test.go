package cmd

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// recordUploadAt records an upload as recordUpload does, stored under
// location.
func recordUploadAt(t *testing.T, project, uploadID, location string, class cargoconfig.StorageClass, size, objects int64) {
	t.Helper()
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), uploadID,
		[]cost.ClassUsage{{StorageClass: class, SizeBytes: size, StoredBytes: size, Objects: objects, Location: location}},
		"us-east-1", uploadID, project, nil))
}

// openOf reports whether uploadID has an open accrual entry.
func openOf(t *testing.T, uploadID string) bool {
	t.Helper()
	for _, e := range accrualEntryOf(t, uploadID) {
		if _, closed := e.ClosedAt(); !closed {
			return true
		}
	}
	return false
}

// TestBudgetReconcile_ADeniedListingOfAnotherProjectsLocation is the #1969
// review's round-4 follow-up: a run with a project lists every project's
// locations, and where each project's identity may list its own buckets
// alone, S3 denies it the others'. That doesn't stop the run: it warns,
// names the location, and closes none of its project's entries as gone,
// since its upload may have been moved there (unlisted, which errs high).
// A denied listing of its own project's locations, and any denied listing
// in a run of every project, still stops the run, writing nothing.
func TestBudgetReconcile_ADeniedListingOfAnotherProjectsLocation(t *testing.T) {
	sibling := reconcileStore(t)
	recordUploadAt(t, "p", "up-1", "s3://b/p", cargoconfig.StorageClassStandard, 1000, 2)
	recordUploadAt(t, "q", "up-2", "s3://qb/q", cargoconfig.StorageClassStandard, 1000, 2)
	f := &fakeBuckets{pageSize: 1000, denied: map[string]bool{"qb": true}}

	var stderr bytes.Buffer
	out, err := reconcileRun(t, f, reconcileOptions{project: "p", apply: true, stderr: &stderr})
	require.NoError(t, err, out)
	assert.Contains(t, out, `"s3://qb/q": not listed, S3 denied it`)
	assert.Contains(t, out, "unlisted")
	assert.Contains(t, out, `S3 denied listing "s3://qb/q", where only other projects' entries are recorded`)
	assert.Contains(t, out, `grant these credentials s3:ListBucket on bucket "qb", or run reconcile as an identity that has it`)
	assert.NotContains(t, out, "--location s3://qb/q", "a --location adds nothing to a run that lists every location")
	assert.Contains(t, stderr.String(), `warning: S3 denied listing "s3://qb/q"`)
	assert.True(t, openOf(t, "up-1"), "not closed as gone: it may have been moved to s3://qb/q")

	before := fileBytes(t, sibling)
	for name, tc := range map[string]struct {
		denied  string
		project string
	}{
		"its own project's location": {"b", "p"},
		"a run of every project":     {"qb", ""},
	} {
		f := &fakeBuckets{pageSize: 1000, denied: map[string]bool{tc.denied: true}}
		out, err := reconcileRun(t, f, reconcileOptions{project: tc.project, apply: true})
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "AccessDenied", name)
		assert.Contains(t, err.Error(), "nothing was changed", name)
		assert.Empty(t, out, name)
	}
	assert.Equal(t, before, fileBytes(t, sibling), "nothing written")

	// Listed, it is closed as gone.
	out, err = reconcileRun(t, &fakeBuckets{pageSize: 1000}, reconcileOptions{project: "p", apply: true})
	require.NoError(t, err, out)
	assert.Contains(t, out, "gone")
	assert.False(t, openOf(t, "up-1"))
}
