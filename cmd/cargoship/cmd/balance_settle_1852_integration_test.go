//go:build integration

package cmd

import (
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// moveFilesOutOfANewChunk does to upload id at prefix what another command,
// such as a second balance, does to one of the chunks a balance wrote: it
// moves that chunk's files into a chunk of its own, stores the manifest, and
// deletes the chunk they were in.
func (e *uploadEmulator) moveFilesOutOfANewChunk(t *testing.T, prefix, id string) {
	t.Helper()
	ctx := context.Background()
	m := e.manifestOf(t, prefix, id)
	var moved string
	for i := range m.Chunks {
		c := &m.Chunks[i]
		if !strings.Contains(c.S3Key, "/chunk-rebalance-") {
			continue
		}
		from := manifest.ResolveObjectKey(m.Prefix, m.Bucket, c.S3Key)
		rel := c.S3Key[:strings.LastIndex(c.S3Key, "/")+1] + "chunk-rebalance-1852" + c.S3Key[strings.Index(c.S3Key, ".tar"):]
		to := manifest.ResolveObjectKey(m.Prefix, m.Bucket, rel)
		_, err := e.s3.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(to),
			CopySource: aws.String(e.bucket + "/" + from)})
		require.NoError(t, err)
		for j := range m.Files {
			if m.Files[j].S3Key == c.S3Key {
				m.Files[j].S3Key = rel
			}
		}
		c.S3Key, moved = rel, from
		break
	}
	require.NotEmpty(t, moved, "the balance wrote a new chunk")
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))
	_, err := e.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(moved)})
	require.NoError(t, err)
}

// TestBalance_InterruptedOnceItsManifestIsStoredFinishes pins #1852's nit 2.
// A balance interrupted as S3 stores its manifest, and the response is lost,
// found the manifest stored, and then ran its removal of the pre-#1012
// manifest and its deletes of the vacated chunks on the interrupted context.
// It failed with "a pre-#1012 manifest of … could not be removed …: context
// canceled", for an upload with none, and left the vacated chunks billed and
// named by nothing, without their keys. Once the manifest is stored, the rest
// of the balance runs on a context the interrupt reaches only a minute later.
func TestBalance_InterruptedOnceItsManifestIsStoredFinishes(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, id := balanceUpload(t, e, "interrupt-stored-1852", 300, 16*1024, 8, "STANDARD")
	manifestKey := manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &balanceFaults{manifestKey: manifestKey, loseManifest: true, afterLostManifest: cancel}
	out, err := e.rebalanceWith(t, ctx, f, prefix, id, 1)
	require.NoError(t, err, out)
	assert.Contains(t, out, "the response to its write was lost")
	assert.Contains(t, out, "Interrupted once the updated manifest was stored")
	assert.NotContains(t, out, "pre-#1012")
	assert.Contains(t, out, "Rebalancing complete!")
	assert.Zero(t, f.deletes, "no new chunk may be deleted")
	e.requireChunksStored(t, prefix, id)
	assert.Empty(t, e.unnamedChunks(t, prefix, id), "every vacated chunk is deleted")
}

// TestBalance_AStoredManifestAnotherCommandChangedIsStored pins #1852's nit
// 4. A balance whose manifest write was stored, with its response lost,
// judged it stored only when the manifest read back named every new chunk
// it wrote. Another command that moved the files out of one of them first,
// as a second balance does, left it judged not stored: the balance failed,
// and the chunks it vacated were left, named by nothing. The keys of its new
// chunks are its own, so any one of them named proves the write stored.
func TestBalance_AStoredManifestAnotherCommandChangedIsStored(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, id := balanceUpload(t, e, "stored-then-moved-1852", 300, 16*1024, 8, "STANDARD")
	manifestKey := manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)
	ctx := context.Background()

	f := &balanceFaults{manifestKey: manifestKey, loseManifest: true, afterLostManifest: func() {
		e.moveFilesOutOfANewChunk(t, prefix, id)
	}}
	out, err := e.rebalanceWith(t, ctx, f, prefix, id, 1)
	require.NoError(t, err, out)
	assert.Contains(t, out, "the response to its write was lost; another command has changed it since")
	assert.Contains(t, out, "Rebalancing complete!")
	assert.Zero(t, f.deletes, "no new chunk may be deleted")
	e.requireChunksStored(t, prefix, id)
	assert.Empty(t, e.unnamedChunks(t, prefix, id), "every vacated chunk is deleted")
}
