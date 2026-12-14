package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// note2012 is the start of the note a write-only writer's cycle leaves
// while its manifest cache entry, written before v0.52.0, records no chain.
const note2012 = "this source's manifest cache entry, as of upload v2, was written before v0.52.0 and records no chain"

// writerWithNote2012 is a heartbeat whose one source has a note, and the
// warning given, as fleet status reads it.
func writerWithNote2012(t *testing.T, now time.Time, warning string) fleet.WriterStatus {
	t.Helper()
	src := map[string]any{"path": "/data", "ok": true, "files": 2, "bytes": 10, "no_changes": true,
		"delta_source": "cache", "head_upload_id": "v2", "note": note2012}
	if warning != "" {
		src["warning"] = warning
	}
	raw, err := json.Marshal(map[string]any{"writer_id": "nas-1", "hostname": "nas.local", "instance_id": "i-1",
		"cargoship_version": "0.52.0", "updated_at": now.Add(-time.Minute), "sources": []any{src}})
	require.NoError(t, err)
	var st fleet.WriterStatus
	require.NoError(t, json.Unmarshal(raw, &st))
	return st
}

// TestFleetStatus_ShowsANote pins the note #2016's review adds to the
// heartbeat (#2012 issuecomment-7508452904). A write-only writer whose
// manifest cache entry was written before v0.52.0, as every one a released
// build wrote was, can't check the chain until the entry expires. A warning
// on every cycle of every such writer would teach operators to ignore
// warnings, so the cycle leaves a note instead. It never makes the writer
// unhealthy. fleet status shows it as the last error only when there is
// nothing else, --json keeps it beside a warning, and fleet monitor doesn't
// warn of it. A heartbeat from an agent before v0.52.0 has none.
func TestFleetStatus_ShowsANote(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	noted := writerWithNote2012(t, now, "")
	assert.True(t, noted.Healthy(), "a note doesn't make the writer unhealthy")
	cmd := NewFleetCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	require.NoError(t, renderFleetTable(cmd, "s3://b/p", []fleet.WriterStatus{noted}, nil, now, fleet.DefaultStaleThreshold))
	rows := fleetTableCells(t, out.String())
	require.Len(t, rows, 2, out.String())
	assert.Equal(t, "yes", rows[1][6])
	assert.True(t, strings.HasPrefix(rows[1][10], "note: "+note2012), "LAST ERROR = %q", rows[1][10])
	assert.Empty(t, healthyWriterWarning(noted), "fleet monitor doesn't warn of a note")

	warned := writerWithNote2012(t, now, "can't confirm v1")
	assert.Equal(t, "warning: can't confirm v1", writerLastError(warned), "a warning comes first")
	raw, err := json.Marshal(warned)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"warning":"can't confirm v1"`)
	assert.Contains(t, string(raw), `"note":"`+note2012, "--json readers see both")

	var old fleet.WriterStatus
	require.NoError(t, json.Unmarshal([]byte(`{"writer_id":"nas-2","sources":[{"path":"/data","ok":true,"files":2,`+
		`"bytes":10,"no_changes":true,"head_upload_id":"v2"}]}`), &old))
	require.Len(t, old.Sources, 1)
	assert.Equal(t, fleet.SourceStatus{Path: "/data", OK: true, Files: 2, Bytes: 10, NoChanges: true, HeadUploadID: "v2"},
		old.Sources[0], "an old heartbeat parses, with no note")
	assert.Empty(t, writerLastError(old))
	raw, err = json.Marshal(old)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), `"note"`, "omitted when empty")
}

// TestRecordCycle_TheLatestCyclesNote pins how a cycle sets the note: it is
// the latest cycle's, kept beside its warning, and a failed cycle clears it,
// as it clears the warning (#1889 item 7).
func TestRecordCycle_TheLatestCyclesNote(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	var ss fleet.SourceStatus
	recordCycleResult(&ss, &syncRunResult{NoChanges: true, PrevUploadID: "v2", ParentNote: note2012}, now)
	assert.True(t, ss.OK)
	assert.Empty(t, ss.Warning, "a note isn't a warning")
	assert.Equal(t, note2012, ss.Note)

	recordCycleResult(&ss, &syncRunResult{NoChanges: true, PrevUploadID: "v2", ParentNote: note2012,
		ParentWarning: "can't confirm v1"}, now)
	assert.Equal(t, "can't confirm v1", ss.Warning)
	assert.Equal(t, note2012, ss.Note, "kept beside a warning")

	recordCycleResult(&ss, &syncRunResult{NoChanges: true, PrevUploadID: "v2"}, now)
	assert.Empty(t, ss.Note, "the latest cycle's")

	ss.Note = note2012
	recordCycleFailure(&ss, &syncRunResult{ParentNote: note2012}, errors.New("cargoship-test 2012: the cycle failed"))
	assert.False(t, ss.OK)
	assert.Empty(t, ss.Note, "a failed cycle clears it")
}
