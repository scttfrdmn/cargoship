package restore

import (
	"testing"

	"github.com/scttfrdmn/cargoship/internal/jsonkeys/jsonkeystest"
)

// TestJob_RequiredSetIsPinnedToItsSchema pins #3170 review, finding 2: the
// keys every job records change only with a step of JobSchema. Load refuses
// a job without one of them, and its way on, running the restore again,
// bills a second retrieval, so a field a later release adds without
// omitempty would do that to every job an earlier release saved.
func TestJob_RequiredSetIsPinnedToItsSchema(t *testing.T) {
	jsonkeystest.RequiredSetPinned(t, &Job{}, "restore.JobSchema", JobSchema, "testdata/required/job.golden")
}
