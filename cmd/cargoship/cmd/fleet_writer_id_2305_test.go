package cmd

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// TestFlagInvalidWriterIDs pins #2305 for the listing: a writer id that
// pipeline.SanitizeWriterID refuses names no agent's prefix, as no agent can
// have it. Whatever is under it, a heartbeat that was read, one that
// wasn't, or none, it is listed as a writer with no usable heartbeat, its
// id made printable and why it was refused, so it is never shown, or
// alerted on, as a writer, and fleet monitor counts it stale.
func TestFlagInvalidWriterIDs(t *testing.T) {
	now := time.Now()
	statuses := []fleet.WriterStatus{
		{WriterID: "ok-1", UpdatedAt: now},
		{WriterID: "w1\nBcc: x@example.invalid", UpdatedAt: now, Hostname: "forged"},
	}
	silent := []fleet.SilentWriter{
		{WriterID: "ok-2", LastActivity: now},
		{WriterID: "a*b", LastActivity: now},
	}
	unreadable := &fleet.UnreadableHeartbeatsError{Writers: map[string]error{
		"ok-3":    errors.New("denied"),
		"..":      errors.New("denied"),
		"writers": errors.New("denied"),
	}}

	st, si, un := flagInvalidWriterIDs(statuses, silent, unreadable)

	require.Len(t, st, 1)
	assert.Equal(t, "ok-1", st[0].WriterID)
	require.NotNil(t, un)
	assert.Equal(t, []string{"ok-3"}, mapKeys(un.Writers))
	ids := map[string]fleet.SilentWriter{}
	for _, s := range si {
		ids[s.WriterID] = s
	}
	require.Len(t, ids, 5, "%+v", si)
	assert.NoError(t, ids["ok-2"].InvalidID)
	for _, id := range []string{"w1 Bcc: x@example.invalid", "a*b", "..", "writers"} {
		s, ok := ids[id]
		if !assert.True(t, ok, "%q isn't listed: %+v", id, si) {
			continue
		}
		assert.Error(t, s.InvalidID, id)
		assert.False(t, s.InFirstBackup(now, time.Hour), "%q is never a new writer in its first backup", id)
		detail := silentWriterDetail(s, now)
		assert.Contains(t, detail, "not a valid writer id", id)
		assert.NotContains(t, detail, "\n", id)
	}

	// None invalid: the lists come back as they were, and no unreadable
	// writers stays nil.
	st, si, un = flagInvalidWriterIDs(statuses[:1], silent[:1], nil)
	assert.Len(t, st, 1)
	assert.Len(t, si, 1)
	assert.Nil(t, un)

	// Every unreadable one invalid: no unreadable error is left.
	_, _, un = flagInvalidWriterIDs(nil, nil, &fleet.UnreadableHeartbeatsError{Writers: map[string]error{"a b": errors.New("x")}})
	assert.Nil(t, un)
}

func mapKeys(m map[string]error) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestFleetStatusRows_InvalidWriterID: in --json a writer whose id is
// invalid is "heartbeat": "invalid_writer_id", with why in
// "invalid_writer_id", and no last_activity or completed_backup, which
// weren't looked at.
func TestFleetStatusRows_InvalidWriterID(t *testing.T) {
	_, si, _ := flagInvalidWriterIDs(nil, []fleet.SilentWriter{{WriterID: "a*b"}}, nil)
	rows := fleetStatusRows(nil, si, time.Now(), fleet.DefaultStaleThreshold)
	require.Len(t, rows, 1)
	assert.Equal(t, "invalid_writer_id", rows[0].Heartbeat)
	assert.Contains(t, rows[0].InvalidWriterID, `writer id "a*b" may contain only`)
	assert.Nil(t, rows[0].LastActivity)
	assert.Nil(t, rows[0].CompletedBackup)
}
