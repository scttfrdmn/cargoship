package cmd

import (
	"context"
	"fmt"
	"io"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// deleteBackupPin returns the backup of a compaction that may still be
// undone that builds on target, the final manifest of upload uploadID that a
// delete under prefix in bucket removes (#2826): one beside a self-contained
// version of target's dataset, among g's final manifests, as dataset prune
// reads them (backupChains). The undo stores the backup back as that
// version's manifest, which chains it to target again. dataset prune keeps
// such a version (#1858); delete read no backup, so it deleted one, and the
// undo then chained the version to a manifest that was gone.
//
// It returns nil for none, and for a target that isn't a final manifest,
// which no backup builds on. unread is why the backups couldn't be read, as
// S3 refuses a read of one, or one is in an archive storage class: delete
// then goes on as v0.54.0, which read none, did, and says so
// (warnBackupsUnread). The stake is an undo that fails loudly, not data.
func deleteBackupPin(ctx context.Context, s3Client *s3.Client, bucket, prefix, uploadID string, target *manifest.Manifest,
	g *deleteGuard) (pin *backupPin, unread error) {
	if target == nil {
		return nil, nil
	}
	fetch := inMemoryFetch(g.finals)
	datasetOf := func(v *manifest.Manifest) string { // as planDeleteDrops counts a dataset
		id, err := manifest.DatasetIDOf(ctx, v, fetch)
		if err != nil {
			return v.UploadID
		}
		return id
	}
	dataset := datasetOf(target)
	var from []*manifest.Manifest
	for _, v := range g.finals {
		if v.UploadID != uploadID && v.PreviousManifestID == "" && datasetOf(v) == dataset {
			from = append(from, v)
		}
	}
	if len(from) == 0 {
		return nil, nil
	}
	byID := byUploadID(g.finals)
	byID[uploadID] = target
	pins, err := backupChains(ctx, s3Client, bucket, prefix, from, byID, g.sources, nil)
	if err != nil {
		return nil, err
	}
	if p, ok := pins[uploadID]; ok {
		return &p, nil
	}
	return nil, nil
}

// backupPinned says why a compaction's backup, pin, pins upload uploadID in
// bucket: the start of the report's line and of the refusal (#2826).
func backupPinned(bucket, uploadID string, pin backupPin) string {
	return fmt.Sprintf("the backup %s, which a prune leaves beside the version it compacts until it has checked the "+
		"compaction, builds on %s, so the compaction of version %s may still be undone onto it, and the undo would "+
		"chain version %s to a manifest this delete removes (#2826)", pin.String(bucket), uploadID, pin.of, pin.of)
}

// warnBackupsUnread says on w, stderr, that the backups that say whether a
// compaction that may still be undone builds on upload uploadID couldn't be
// read (deleteBackupPin), and why, written so it can't act on the terminal
// (terminalSafe): the delete goes on, as v0.54.0, which read none, did. It
// says nothing for a nil err.
func warnBackupsUnread(w io.Writer, uploadID string, err error) {
	if err == nil {
		return
	}
	_, _ = fmt.Fprintln(w, terminalSafe(fmt.Sprintf("Warning: delete: the backups a prune leaves beside the versions of "+
		"upload %s's dataset, which say whether the compaction of one may still be undone onto it, couldn't be read "+
		"(%v), so the delete goes on as v0.54.0, which read none, did. dataset prune keeps a version such a backup builds "+
		"on: its undo would chain the compacted version to a manifest this delete removes, and a restore of that version "+
		"then fails (#2826).", uploadID, err)))
}
