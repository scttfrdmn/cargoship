//go:build integration

package cmd

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPrune_AnInterruptedCompactionsBackupIsMarkedNotDeleted pins the review
// of #2665, round 6, finding 1. A prune stopped between storing its
// compaction and checking it leaves the backup, and the next prune keeps the
// versions it builds on. Its advice was to copy the backup elsewhere and
// delete it, which left a compaction a release before v0.55.0 stored with
// nothing that tells it is one, and a balance took one whose merged entries
// are in a layout it doesn't recognize for wholly its own. Now it says to
// record the check on the backup, by the CopyObject it names, and keep it.
// Done as it says, the next prune prunes, and the backup stays; the
// compaction records itself too.
func TestPrune_AnInterruptedCompactionsBackupIsMarkedNotDeleted(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "mark-checked-2665"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	interrupt := interruptCompaction(kept)
	raceProxy(t, interrupt)
	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	interrupt.off.Store(true)
	require.Error(t, err, out)
	bak := e.backups(t, prefix)
	require.Len(t, bak, 1)
	require.NotNil(t, e.manifestOf(t, prefix, kept).Compaction, "the compaction records itself")

	out, err = e.pruneKeeping(t, prefix, dataset, 1)
	require.Error(t, err, out)
	assert.Contains(t, out, "Keep: version "+pruned)
	assert.Contains(t, out, "record on the backup that its compaction is checked")
	assert.Contains(t, out, "aws s3api copy-object --bucket "+e.bucket+" --key "+bak[0]+" --copy-source "+e.bucket+"/"+bak[0]+
		" --metadata-directive REPLACE --metadata cargoship-compaction=checked --content-type application/json --content-encoding gzip")
	assert.NotContains(t, out, "elsewhere and delete it")

	// As the advice says.
	_, err = e.s3.CopyObject(context.Background(), &s3.CopyObjectInput{
		Bucket: aws.String(e.bucket), Key: aws.String(bak[0]), CopySource: aws.String(e.bucket + "/" + bak[0]),
		MetadataDirective: types.MetadataDirectiveReplace, Metadata: map[string]string{"cargoship-compaction": "checked"},
		ContentType: aws.String("application/json"), ContentEncoding: aws.String("gzip"),
	})
	require.NoError(t, err)

	out, err = e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Pruned 1 version(s)")
	assert.Equal(t, bak, e.backups(t, prefix), "the backup stays")
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}
