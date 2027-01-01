package pipeline

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
)

// runClosed runs p on root, and then closes it, as a command closes its
// pipeline once it is done with the run's upload (#3155 review, round 3): so
// the lock of the upload's runs under this state directory is released, and a later run
// of the upload in the test, as a resume, can take it.
func runClosed(ctx context.Context, p *Pipeline, root string) (*Result, error) {
	defer func() { _ = p.Close() }()
	return p.Run(ctx, root)
}

// TestDeleteDryRunWay_TellsACompletedUploadFromAnInterruptedOne pins #3155
// review, round 3, item C: the way on said that the delete is refused of an
// upload written to in the last few minutes, and to wait. `cargoship
// delete` deletes a completed upload at once, however recently it was
// written; only an interrupted one is refused then. It says to delete only
// an upload the dry run shows interrupted, never one it shows completed,
// and that a run on another host completing the upload between the dry run
// and the delete is the window #3112 closes.
func TestDeleteDryRunWay_TellsACompletedUploadFromAnInterruptedOne(t *testing.T) {
	way := DeleteDryRunWay("cargoship delete s3://b/p/uploads/u1 --dry-run", "cargoship delete s3://b/p/uploads/u1", "u1")
	assert.NotContains(t, way, "last few minutes", "a completed upload's delete isn't refused by its age")
	for _, want := range []string{
		"`cargoship delete s3://b/p/uploads/u1 --dry-run`",
		"`Will delete upload: u1`", "COMPLETED", "don't delete it",
		"`Will delete interrupted upload: u1`", "`Will delete upload with no manifest: u1`",
		"`cargoship delete s3://b/p/uploads/u1`",
		"another host", "#3112",
	} {
		assert.Contains(t, way, want)
	}
}
