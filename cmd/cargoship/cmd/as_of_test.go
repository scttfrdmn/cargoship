package cmd

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestParseAsOf: --as-of names a day where the user is, through its last
// instant (#1043). It used to be read as a UTC date.
func TestParseAsOf(t *testing.T) {
	west := time.FixedZone("UTC-8", -8*3600)
	got, err := parseAsOf("2026-03-10", west)
	require.NoError(t, err)
	assert.True(t, got.Equal(time.Date(2026, 3, 11, 7, 59, 59, 999999999, time.UTC)), "got %v", got)

	madeThatEvening := time.Date(2026, 3, 11, 4, 0, 0, 0, time.UTC) // 20:00 on the 10th in UTC-8
	assert.False(t, madeThatEvening.After(got), "a version made that evening, local time, is as of that day")

	// A day that is 23 hours long still ends at the next local midnight.
	ny, err := time.LoadLocation("America/New_York")
	if err == nil {
		got, err = parseAsOf("2026-03-08", ny) // US DST starts
		require.NoError(t, err)
		assert.Equal(t, "2026-03-08 23:59:59.999999999 -0400 EDT", got.String())
	}

	zero, err := parseAsOf("", west)
	require.NoError(t, err)
	assert.True(t, zero.IsZero())

	_, err = parseAsOf("10/03/2026", west)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "YYYY-MM-DD")
}
