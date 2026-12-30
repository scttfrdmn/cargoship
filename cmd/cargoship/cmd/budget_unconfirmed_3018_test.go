package cmd

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// #3018: a run stopped during its first chunk, whose only chunk write S3
// never answered (SentUnanswered, no StoredData), was told it "stored
// data", at s3://BUCKET/PREFIX.

func TestRanBudgetHold_ARunWhoseOnlyWritesWentUnansweredMayHaveStoredData(t *testing.T) {
	for _, c := range []struct {
		name   string
		result *pipeline.Result
		may    bool
	}{
		{"its only write unanswered", &pipeline.Result{SentUnanswered: true}, true},
		{"a chunk stored, and a write unanswered", &pipeline.Result{StoredData: true, SentUnanswered: true}, false},
		{"a chunk stored", &pipeline.Result{StoredData: true}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			store, load := sharedCeiling(t)
			load.location = "s3://b/p"
			hold, err := enforceBudgetCaps(context.Background(), io.Discard, gateManager(t, store), "", "STANDARD", "us-east-1", load)
			require.NoError(t, err)
			assert.Equal(t, "s3://b/p", hold.Location(), "the gate records it")
			nameBudgetHold(io.Discard, hold, "upload-u")
			ranBudgetHold(io.Discard, hold, c.result, "s3://b/p")
			var warn bytes.Buffer
			endBudgetHold(&warn, hold)

			assert.Equal(t, []string{"upload-u"}, heldUploads(t, store), "S3 may hold what it sent: it is left")
			assert.Equal(t, c.may, hold.Unconfirmed())
			assert.Equal(t, c.may, strings.Contains(warn.String(), "upload upload-u may have stored data that no record counts"), warn.String())
			assert.Equal(t, !c.may, strings.Contains(warn.String(), "upload upload-u stored data that no record counts"), warn.String())
			assert.Contains(t, warn.String(), "`cargoship delete s3://b/p/uploads/upload-u --dry-run`")
			assert.Contains(t, warn.String(), "`cargoship resume upload-u`")
			// #3018 review, round 2: only for an unconfirmed one does a
			// first dry run that finds nothing there lead to its release.
			if c.may {
				assert.Contains(t, warn.String(), "If the first dry run already says that, its URL is the run's own")
			} else {
				assert.Contains(t, warn.String(), "If the first dry run already says that, don't release: its run stored data")
				assert.NotContains(t, warn.String(), "run the dry run again 15 minutes")
			}
			assert.NotContains(t, warn.String(), "s3://BUCKET/PREFIX")

			held, err := gateManager(t, store).GateReservations("", true)
			require.NoError(t, err)
			require.Len(t, held, 1)
			assert.Equal(t, c.may, held[0].Unconfirmed, "later refusals and budget status say so too")
			assert.Equal(t, "s3://b/p", held[0].Location)
		})
	}
}

func TestResumeGateLoad_NamesTheUploadsLocation(t *testing.T) {
	src := t.TempDir()
	state := &resume.UploadState{UploadID: "upload-r", StartTime: time.Now().Add(-time.Hour), SourceDir: src, Bucket: "b",
		Prefix: "p/", Region: "us-east-1", TotalFiles: 2, TotalBytes: 2 << 20, CompletedFiles: 1, CompletedBytes: 1 << 20,
		Settings: &resume.UploadSettings{FileChecksums: true, TransferMode: resume.TransferModeChunked}}
	load := resumeGateLoad(context.Background(), state)
	assert.Equal(t, "s3://b/p", load.location)
	// And a resume's load split into what its runs stored and the rest.
	split := resumedLoad(budgetLoad{sizeGB: 1, location: "s3://b/p"}, state)
	require.NotNil(t, split.stored)
	assert.Equal(t, "s3://b/p", split.location)
}
