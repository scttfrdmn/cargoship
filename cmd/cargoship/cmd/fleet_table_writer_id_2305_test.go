package cmd

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// TestRenderFleetTable_WriterIDIsPrintable pins #2305 for the status table:
// WRITER was the only column not made printable, and a writer id comes from
// an S3 key, so a key with a terminal escape or a newline under writers/
// wrote it to the operator's terminal as it was.
func TestRenderFleetTable_WriterIDIsPrintable(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	const esc = "\x1b]0;owned\x07"
	cmd := NewFleetCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	require.NoError(t, renderFleetTable(cmd, "s3://b/p",
		[]fleet.WriterStatus{{WriterID: "w1" + esc, UpdatedAt: now, Sources: []fleet.SourceStatus{{Path: "/d", OK: true}}}},
		[]fleet.SilentWriter{{WriterID: "w2\nX-Injected: yes" + esc, ListErr: errors.New("list nas/writers/w2\n" + esc + "/: denied")}},
		now, fleet.DefaultStaleThreshold))
	assert.NotContains(t, out.String(), "\x1b", "a terminal escape from the key reached the table")
	assert.NotContains(t, out.String(), "\x07")
	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	require.Len(t, lines, 3, "a newline in a writer id split its row:\n%s", out.String())
	assert.True(t, strings.HasPrefix(lines[1], "w1]0;owned "), "%q", lines[1])
	assert.True(t, strings.HasPrefix(lines[2], "w2 X-Injected: yes]0;owned "), "%q", lines[2])
}
