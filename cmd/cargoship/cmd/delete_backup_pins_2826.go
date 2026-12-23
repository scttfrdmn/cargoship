package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"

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
// which no backup builds on. unread is why the backups couldn't be read, for
// an error backupUnusable takes: delete then goes on as v0.54.0, which read
// none, did, and says so (warnBackupsUnread). The stake is an undo that
// fails loudly, not data. Any other error, as S3 throttling or failing, a
// timeout or a cancelled context, is err, the delete's (the #2839 review,
// finding 1): it went on past a 503.
//
// The #2839 review, finding 2: a version is of another dataset only when it
// and target each record a dataset ID, and those differ. One that records
// none, as one a release before #521 stored, is of the dataset at its
// chain's root (manifest.DatasetIDOf), which a self-contained one is of its
// own, so a compacted version of such a chain, whose backup builds on
// target, was left out. backupChains follows only the links the backups
// and manifests record, so including one of another dataset pins nothing.
func deleteBackupPin(ctx context.Context, s3Client *s3.Client, bucket, prefix, uploadID string, target *manifest.Manifest,
	g *deleteGuard) (pin *backupPin, unread, err error) {
	if target == nil {
		return nil, nil, nil
	}
	var from []*manifest.Manifest
	for _, v := range g.finals {
		other := v.DatasetID != "" && target.DatasetID != "" && v.DatasetID != target.DatasetID
		if v.UploadID != uploadID && v.PreviousManifestID == "" && !other {
			from = append(from, v)
		}
	}
	if len(from) == 0 {
		return nil, nil, nil
	}
	byID := byUploadID(g.finals)
	byID[uploadID] = target
	pins, err := backupChains(ctx, s3Client, bucket, prefix, from, byID, g.sources, nil)
	switch {
	case err != nil && backupUnusable(err):
		return nil, err, nil
	case err != nil:
		return nil, nil, err
	}
	if p, ok := pins[uploadID]; ok {
		return &p, nil, nil
	}
	return nil, nil, nil
}

// backupUnusable reports whether err, of a read of the backups beside a
// dataset's versions (backupChains), says the backup can't be used by any
// undo of its compaction either (the #2839 review, finding 1): S3 denies the
// read (manifest.IsAccessDenied), the backup is in an archive storage class
// S3 serves no GET of until it is restored (archivedBackup), or it isn't a
// manifest that can be read (unreadableBackup). A delete warns of those and
// goes on, as v0.54.0, which read none, did.
func backupUnusable(err error) bool {
	var apiErr smithy.APIError
	var unreadable *unreadableBackup
	return manifest.IsAccessDenied(err) || errors.As(err, &unreadable) ||
		errors.As(err, &apiErr) && apiErr.ErrorCode() == "InvalidObjectState"
}

// backupPinned says why a compaction's backup, pin, pins upload uploadID in
// bucket: the start of the report's line and of the refusal (#2826).
//
// The #2839 review, nit: written so it can't act on the terminal
// (terminalSafe), as the backup's key and the version are what a listing
// returned.
func backupPinned(bucket, uploadID string, pin backupPin) string {
	of := terminalSafe(pin.of)
	return fmt.Sprintf("the backup %s, which a prune leaves beside the version it compacts until it has checked the "+
		"compaction, builds on %s, so the compaction of version %s may still be undone onto it, and the undo would "+
		"chain version %s to a manifest this delete removes (#2826)", terminalSafe(pin.String(bucket)),
		terminalSafe(uploadID), of, of)
}

// reportPin says, on stdout as report does, that g.pin, the backup of a
// compaction that may still be undone, builds on upload uploadID, and, with
// o.dependents, that the delete goes on and the undo will fail (#2826).
func (g *deleteGuard) reportPin(uploadID string, o guardOverrides) {
	if g.pin == nil {
		return
	}
	fmt.Printf("\n⛔ A compaction's backup builds on %s: %s.\n", terminalSafe(uploadID), backupPinned(g.bucket, uploadID, *g.pin))
	if o.dependents {
		fmt.Printf("   --allow-dependents set: proceeding anyway — an undo of that compaction WILL chain version %s "+
			"to a manifest that is gone, and a restore of it then fails.\n", terminalSafe(g.pin.of))
	}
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
