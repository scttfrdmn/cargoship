//go:build integration && unix

package cmd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRunOneSync_ARefusalThatCantBeRecordedWarns pins the branch of #2016's
// N2 where the entry can't record that the chain of its version can't be
// read: the cycle doesn't fail, it leaves the note, and it warns that the
// next cycle asks again, which that cycle then does, and records.
func TestRunOneSync_ARefusalThatCantBeRecordedWarns(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, _, vs := chainLinkDataset2012(t, e, nil)
	dropEntryChain(t, p)
	restore := readOnlyCache(t, p)

	res, err := runOneSync(ctx, p)
	require.NoError(t, err, "a refusal the entry can't record doesn't fail the cycle")
	assert.True(t, res.NoChanges)
	assert.Contains(t, res.ParentNote, "records no chain")
	assert.Contains(t, res.ParentWarning, "couldn't record in this source's manifest cache entry that the chain upload "+
		vs[2].UploadID+" runs through can't be read (")
	assert.Contains(t, res.ParentWarning, "so the next cycle asks again")
	restore()
	assert.Empty(t, entryChainUnread(t, p), "nothing was recorded")

	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.Empty(t, res.ParentWarning, "the next cycle asks again, and records it")
	assert.NotEmpty(t, entryChainUnread(t, p))
}
