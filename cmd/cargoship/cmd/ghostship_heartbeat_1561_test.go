package cmd

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestRecordCycleResult_HeadAndWarning pins what a cycle puts in the
// heartbeat for #1561: head_upload_id, the version the source's next cycle
// builds on, which `cargoship delete` checks; and the warning a cycle that
// worked around a missing or unconfirmed parent leaves for the operator.
func TestRecordCycleResult_HeadAndWarning(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name        string
		before      fleet.SourceStatus
		res         *syncRunResult
		wantHead    string
		wantWarning string
	}{
		{
			name:        "a cycle that wrote a version builds on it next",
			res:         &syncRunResult{Result: &pipeline.Result{Success: true, UploadID: "v3"}, PrevUploadID: "v2", ParentWarning: "v2 was deleted"},
			wantHead:    "v3",
			wantWarning: "v2 was deleted",
		},
		{
			name:     "a cycle with no changes builds on the version it found",
			res:      &syncRunResult{NoChanges: true, PrevUploadID: "v2"},
			wantHead: "v2",
		},
		{
			name:     "a warning clears when the next cycle has none",
			before:   fleet.SourceStatus{HeadUploadID: "v2", Warning: "can't confirm v2"},
			res:      &syncRunResult{NoChanges: true, PrevUploadID: "v2"},
			wantHead: "v2",
		},
		{
			name:     "a dry run leaves the head as it was",
			before:   fleet.SourceStatus{HeadUploadID: "v2"},
			res:      &syncRunResult{PrevUploadID: "v2"},
			wantHead: "v2",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ss := tc.before
			recordCycleResult(&ss, tc.res, now)
			assert.True(t, ss.OK)
			assert.Equal(t, tc.wantHead, ss.HeadUploadID)
			assert.Equal(t, tc.wantWarning, ss.Warning)
		})
	}
}

// TestRenderFleetTable_ShowsAWarning: a writer whose last cycle worked around
// a missing or unconfirmed parent is healthy (the cycle succeeded), and fleet
// status shows the warning where an error would be (#1561).
func TestRenderFleetTable_ShowsAWarning(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	statuses := []fleet.WriterStatus{{
		WriterID: "nas-1", Hostname: "nas.local", CargoshipVersion: "0.51.0", UpdatedAt: now.Add(-time.Minute),
		Sources: []fleet.SourceStatus{{Path: "/data", OK: true, Warning: "can't confirm upload v2"}},
	}}
	cmd := NewFleetCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	require.NoError(t, renderFleetTable(cmd, "s3://b/p", statuses, nil, now))
	rows := fleetTableCells(t, out.String())
	require.Len(t, rows, 2, out.String())
	assert.Equal(t, "yes", rows[1][6], "a warning doesn't make the writer unhealthy")
	assert.True(t, strings.HasPrefix(rows[1][10], "warning: can't confirm upload v2"), "LAST ERROR = %q", rows[1][10])
}
