package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// deleteBackupPin returns the backup of a compaction that may still be
// undone that builds on target, the final manifest of upload uploadID that a
// delete under prefix in bucket removes (#2826): one beside a version of
// target's dataset that records a compaction, among g's final manifests, as
// dataset prune reads them (backupChainsOf). The undo stores the backup back
// as that version's manifest, which chains it to target again. dataset prune
// keeps such a version (#1858); delete read no backup, so it deleted one,
// and the undo then chained the version to a manifest that was gone.
//
// It returns nil for none, and for a target that isn't a final manifest,
// which no backup builds on. unread are the versions whose backups couldn't
// be read, for an error backupUnusable takes, each with why: delete then goes
// on as v0.54.0, which read none, did, and says so (warnBackupsUnread). The
// stake is an undo that fails loudly, not data. Each version's backups are
// read on their own, so one that can't be used hides no other's pin (the
// #2839 review, round 2, finding 2). Any other error, as S3 throttling or
// failing, a timeout or a cancelled context, is err, the delete's (the #2839
// review, finding 1): it went on past a 503.
//
// The #2839 review, finding 2: a version is of another dataset only when it
// and target each record a dataset ID, and those differ. One that records
// none, as one a release before #521 stored, is of the dataset at its
// chain's root (manifest.DatasetIDOf), which a self-contained one is of its
// own, so a compacted version of such a chain, whose backup builds on
// target, was left out. backupChainsOf follows only the links the backups
// and manifests record, so including one of another dataset pins nothing.
// Round 2, finding 1: only a version that records its compaction
// (manifest.Manifest.Compaction) is read, as only a compaction has a backup
// beside it. Taking every self-contained version that records no dataset
// ID cost two HEADs for each dataset a release before #521 stored, of one
// version each. A compaction a release before v0.55.0 stored records none,
// so its backup isn't read: v0.54.0 read none either.
func deleteBackupPin(ctx context.Context, s3Client *s3.Client, bucket, prefix, uploadID string, target *manifest.Manifest,
	g *deleteGuard) (pin *backupPin, unread []backupUnread, err error) {
	if target == nil {
		return nil, nil, nil
	}
	var from []*manifest.Manifest
	for _, v := range g.finals {
		other := v.DatasetID != "" && target.DatasetID != "" && v.DatasetID != target.DatasetID
		if v.UploadID != uploadID && v.PreviousManifestID == "" && v.Compaction != nil && !other {
			from = append(from, v)
		}
	}
	if len(from) == 0 {
		return nil, nil, nil
	}
	byID := byUploadID(g.finals)
	byID[uploadID] = target
	pins, unread, err := backupChainsOf(ctx, s3Client, bucket, prefix, from, byID, g.sources, nil, backupUnusable)
	if err != nil {
		return nil, nil, err
	}
	if p, ok := pins[uploadID]; ok {
		return &p, unread, nil
	}
	return nil, unread, nil
}

// backupUnusable reports whether err, of a read of the backups beside a
// version (pendingBackupsOf), says the backup can't be used by any undo of
// its compaction either (the #2839 review, finding 1): S3 denies the read
// (manifest.IsAccessDenied; a HEAD's 403 carries no code, so one a skewed
// clock gets is taken so too, and warnBackupsUnread says which), the backup
// is in an archive storage class S3 serves no GET of until it is restored
// (archivedBackup), or its body, read whole, doesn't decode as a manifest
// (unreadableBackup). A delete warns of those and goes on, as v0.54.0, which
// read none, did.
//
// Round 2, finding 3: a read that the connection cut off, timed out or was
// cancelled is no such answer: it is the delete's. Round 3: that holds only
// outside an *unreadableBackup. The body is read whole before it is
// decoded, outside it (readPendingBackup), so a cut-off body inside one, as
// of a stored gzip cut short, is lasting corruption, which no undo can use
// either: failing every delete over it was a new refusal for good.
func backupUnusable(err error) bool {
	var unreadable *unreadableBackup
	if errors.As(err, &unreadable) {
		return true
	}
	var netErr net.Error
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) || errors.As(err, &netErr) {
		return false
	}
	var apiErr smithy.APIError
	return manifest.IsAccessDenied(err) || errors.As(err, &apiErr) && apiErr.ErrorCode() == "InvalidObjectState"
}

// headForbidden reports whether err is S3's 403 to a HEAD, which carries no
// error code: a role without s3:GetObject on the object gets it, and so does
// a request signed with a clock S3 finds skewed (the #2839 review, round 2,
// finding 5).
func headForbidden(err error) bool {
	var opErr *smithy.OperationError
	var respErr *awshttp.ResponseError
	return errors.As(err, &opErr) && opErr.Operation() == "HeadObject" && errors.As(err, &respErr) &&
		respErr.HTTPStatusCode() == http.StatusForbidden
}

// samePin reports whether a and b are the same backup's pin: at the same
// key, of the same version, stored at the same time (the #2839 review,
// round 2, finding 4).
func samePin(a, b *backupPin) bool {
	return a != nil && b != nil && a.key == b.key && a.of == b.of && a.stored.Equal(b.stored)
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
	termsafe.Printf("\n⛔ A compaction's backup builds on %s: %s.\n", terminalSafe(uploadID), backupPinned(g.bucket, uploadID, *g.pin))
	if o.dependents {
		termsafe.Printf("   --allow-dependents set: proceeding anyway — an undo of that compaction WILL chain version %s "+
			"to a manifest that is gone, and a restore of it then fails.\n", terminalSafe(g.pin.of))
	}
}

// warnBackupsUnread says on w, stderr, for each of unread but those of
// versions in said, that the backups beside that version, which say
// whether its compaction may still be undone onto upload uploadID, couldn't
// be read (deleteBackupPin), and why, written so it can't act on the
// terminal (terminalSafe): the delete goes on, as v0.54.0, which read none,
// did. A HEAD S3 answered 403 is said to be one (headForbidden), so a
// skewed clock shows there.
func warnBackupsUnread(w io.Writer, uploadID string, unread, said []backupUnread) {
	for _, u := range unread {
		if slices.ContainsFunc(said, func(s backupUnread) bool { return s.of == u.of }) {
			continue
		}
		why := u.err.Error()
		if headForbidden(u.err) {
			why = "S3 answered 403 to the backup's HEAD, as it does a role without s3:GetObject on it, or a request " +
				"signed with a clock S3 finds skewed: " + why
		}
		_, _ = fmt.Fprintln(w, terminalSafe(fmt.Sprintf("Warning: delete: the backups a prune leaves beside version %s, "+
			"which say whether its compaction may still be undone onto upload %s, couldn't be read (%s), so the delete "+
			"goes on as v0.54.0, which read none, did. dataset prune keeps a version such a backup builds on: its undo "+
			"would chain version %s to a manifest this delete removes, and a restore of it then fails (#2826).", u.of,
			uploadID, why, u.of)))
	}
}
