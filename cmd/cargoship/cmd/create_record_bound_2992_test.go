package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestRecordCompletedBounded pins the record a resume makes of an upload
// it finds completed, which nothing recorded (#2992, and the #3090 review,
// 2). It loads a manager of its own, for an upload this machine has a
// resume state of, under the store context a record's own manager is
// loaded under, which outlives the caller's: a caller whose context ended,
// as one a signal ended, still has the upload recorded, priced from the
// table, the end having cut its live prices short. With no state it loads
// nothing, and a store that can't be loaded is said, and records nothing.
func TestRecordCompletedBounded(t *testing.T) {
	for _, tc := range []struct {
		name     string
		state    bool // this machine has a resume state of the upload
		corrupt  bool // the budget store can't be loaded
		ended    bool // the caller's context ended
		recorded bool
		said     string
	}{
		{name: "a state", state: true, recorded: true},
		{name: "a state, the caller's context ended", state: true, ended: true, recorded: true},
		{name: "no state", state: false},
		{name: "a store that can't be loaded", state: true, corrupt: true, said: "cost tracking skipped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			store := os.Getenv("CARGOSHIP_BUDGET_STORE")
			id := fmt.Sprintf("20261230-%016x", time.Now().UnixNano())
			m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, Bucket: "b", Prefix: "p",
				CreatedAt:   time.Now().UTC().Add(-time.Hour).Truncate(time.Second),
				Files:       []manifest.FileEntry{{Path: "/src/a", Size: 1 << 20}},
				TotalChunks: 1, Chunks: []manifest.ChunkEntry{{S3Key: "p/uploads/" + id + "/shard-0/chunk-0.tar.zst",
					CompressedSize: 1 << 20}}}
			if tc.state {
				require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, StorageClass: "STANDARD",
					TotalBytes: 1 << 20, Settings: &resume.UploadSettings{ProjectID: "p"}}))
				t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })
			}
			if tc.corrupt {
				require.NoError(t, os.WriteFile(store, []byte("{not json"), 0o600))
			}
			ctx, end := context.WithCancel(context.Background())
			defer end()
			if tc.ended {
				end()
			}
			var warn strings.Builder
			recordCompletedBounded(ctx, &warn, &pipeline.CompletedUploadError{UploadID: id},
				completedCost{projectID: "p", region: "us-east-1", location: "s3://b/p"})(m)
			if tc.said != "" {
				assert.Contains(t, warn.String(), tc.said)
			}
			if tc.corrupt {
				return
			}
			entries := accrualEntryOf(t, id)
			if !tc.recorded {
				assert.Empty(t, entries, warn.String())
				assert.Empty(t, warn.String(), "nothing to record, and nothing said")
				return
			}
			require.Len(t, entries, 1, "recorded once: %s", warn.String())
		})
	}
}
