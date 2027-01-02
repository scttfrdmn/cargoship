//go:build integration

package cmd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBalance_RefusesAKeyNoRunWritesInTheRootItReadsIn pins #3079, 2, through
// the command: a balance under the prefix uploads reads a chunk gone from its
// key at its key before #1637, in the bucket root's uploads/<id>/, which also
// holds an object at a key no CargoShip run writes in an upload's root.
// That refused nothing, and --execute went on beside what something else
// keeps there. The dry run says --execute would be refused, and --execute
// refuses, outright, writing nothing, with no command that removes it; with
// it gone, the balance runs.
func TestBalance_RefusesAKeyNoRunWritesInTheRootItReadsIn(t *testing.T) {
	ctx := context.Background()
	e := newUploadEmulator(t)
	prefix, id := balanceUpload(t, e, prior1637, 2, 16*1024, 4, "STANDARD")
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	prior := e.rebalanced1637(t, m)
	require.False(t, e.stored3010(t, prior1637+"/"+prior), "the chunk is gone from its key")
	odd := "uploads/" + id + "/notes.txt"
	e.putBytes(t, odd, []byte("cargoship-test 3079: an object no CargoShip run writes"))
	before := e.keys(t, prefix)

	out, err := e.balance(t, prefix, id, nil, "--dry-run")
	assert.Error(t, err, out)
	assert.Contains(t, out, "This balance --execute would be REFUSED")

	out, err = e.balance(t, prefix, id, nil, "--execute")
	t.Log(out, err)
	assert.Equal(t, before, e.keys(t, prefix), "nothing was written or deleted")
	assert.NotContains(t, out, "Files moved")
	require.Error(t, err, out)
	msg := err.Error()
	for _, want := range []string{
		"refusing to balance upload " + id + ", so nothing was read or written",
		"\n  - s3://" + e.bucket + "/" + odd + ": aws s3api head-object --bucket " + e.bucket + " --key " + odd + "\n",
		"at keys no CargoShip run writes in an upload's root",
		"Leave all of it where it is",
		"What to do: don't balance this upload",
	} {
		assert.Contains(t, msg, want)
	}
	for _, rm := range []string{"aws s3 rm", "abort-multipart-upload", "unless"} {
		assert.NotContains(t, msg, rm)
	}
	assert.True(t, e.stored3010(t, odd), "it is where it was")

	e.deleteKeys(t, odd)
	out, err = e.balance(t, prefix, id, nil, "--execute")
	require.NoError(t, err, out)
	requireMovedFiles(t, out)
}
