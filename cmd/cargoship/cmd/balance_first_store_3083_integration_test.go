//go:build integration

package cmd

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBalance_BooksItsNewChunksFromItsFirstStore pins #3083 end to end: the
// entry `balance --execute` opens for its new chunks starts when it first
// stored one, before its manifest was stored and the balance recorded, and
// is recorded at that record, so the storage S3 billed over the balance's
// run is booked.
func TestBalance_BooksItsNewChunksFromItsFirstStore(t *testing.T) {
	e := newUploadEmulator(t)
	deletionStore(t)
	prefix, id := recordedUpload(t, e, "bal", 2, 16<<10)

	started := time.Now()
	_, written := e.balanceOnce(t, prefix, id)
	done := time.Now()
	c := cohortOf(t, id, rangeOfKeys(t, written))
	require.NotNil(t, c.Resumed, "recorded at the balance's record, after its first store: %+v", c)
	assert.True(t, c.Start.Before(c.Resumed.At), "from its first store, before its record")
	assert.WithinRange(t, c.Start, started.Add(-time.Second), done.Add(time.Second), "during the balance")
	assert.WithinRange(t, c.Resumed.At, started.Add(-time.Second), done.Add(time.Second), "recorded during the balance")
	assert.Equal(t, c.Start, c.AccrueFrom)
	assertReconciledClean(t, "after the balance")
}
