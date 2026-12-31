package cmd

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// prunePlanned is the plan of a prune (planPrune), with the backups that
// keep a version it would otherwise remove (pins, by the version kept; of
// them, pinned), and whether it said another backup beside a version it
// keeps (noted, sayBackups).
type prunePlanned struct {
	plan   *manifest.PrunePlan
	pins   map[string]backupPin
	pinned []*manifest.Manifest
	noted  bool
}

// result is the result of a prune that went as planned: exit 1 (ErrSilent)
// when a backup kept a version (#1858 review round 4) or was said beside
// one it keeps (the #3201 review, round 2), so a scheduled prune doesn't
// pass over it.
func (p prunePlanned) result() error {
	if len(p.pinned) > 0 || p.noted {
		return ErrSilent
	}
	return nil
}

// planPrune plans the prune of members, the versions of a dataset under
// prefix in bucket, read with all of the uploads there (sources, by upload
// ID), that keeps the keepLast newest, and says on w each backup of
// backups, its listing's, that the plan doesn't say elsewhere (sayBackups).
//
// #1858 review round 3: and the versions that the backup of a compaction
// that may still be undone builds on, read after the manifests. Its undo
// chains the compacted version to them again. #2802: read before the plan,
// which is made once, with them. A plan made first without them returned
// its refusal, as of a compaction of a version whose parent a backup pins,
// which the plan with them doesn't make, and the pins were never read.
func planPrune(ctx context.Context, w io.Writer, s3Client *s3.Client, bucket, prefix string, keepLast int,
	members, all []*manifest.Manifest, sources map[string]manifest.ManifestSource, backups []listedBackup,
	fetch manifest.ChainFetcher) (prunePlanned, error) {
	newest, older := manifest.KeptByKeepLast(members, keepLast)
	pins, err := backupChains(ctx, s3Client, bucket, prefix, newest, byUploadID(all), sources, nil)
	if err != nil {
		return prunePlanned{}, fmt.Errorf("unable to read the backups beside the kept versions, so nothing was "+
			"changed: %w", err)
	}
	p := prunePlanned{pins: pins, pinned: pinnedVersions(older, pins)}
	ids := make([]string, len(p.pinned))
	for i, m := range p.pinned {
		ids[i] = m.UploadID
	}
	if p.plan, err = manifest.PlanKeepLast(ctx, members, keepLast, fetch, ids...); err != nil {
		return prunePlanned{}, err
	}
	if p.noted, err = sayBackups(ctx, w, s3Client, bucket, backups, members, sources, p); err != nil {
		return prunePlanned{}, err
	}
	return p, nil
}

// backupNotes returns what a prune says of each backup its listing found
// (backups, listUploadKeys) beside a version of the dataset it keeps,
// members: the advice that version calls for, by what prune read of its
// manifest (sources, by upload ID), with the ETag it read (backupRule). A
// backup at a key in named is said elsewhere, where it keeps a version
// (printPins). One beside a version in skip, by upload ID, is too, or goes:
// beside a version the prune compacts, the one at the key its compaction
// stores its own at stops it, and says so (leftoverBackupError; its dry
// run's sayBackupStopsOnExecute), and a compaction is beside one at another
// key, a release before v0.44.0's, once it is stored; and beside a version
// it removes, or beside none, a backup is beside no version a reader reads
// once the prune is done.
//
// The #3201 review, round 2: a backup was said only where it kept a version
// or stopped a compaction, so one beside a version that builds on the one
// before it, which the next prune kept and didn't compact, was never said
// again, while a writer that can't read its manifests took the version for
// compacted (throughCompaction), and the advice to run prune again, for a
// manifest changed since, led nowhere. Each is said now, by every prune and
// its dry run. One beside a compaction is said when it records no check,
// by its HEAD, as a checked one marks the compaction, and stays.
func backupNotes(ctx context.Context, s3Client *s3.Client, bucket string, backups []listedBackup,
	members []*manifest.Manifest, sources map[string]manifest.ManifestSource, named, skip map[string]bool) ([]string, error) {
	byID := byUploadID(members)
	var notes []string
	for _, b := range backups {
		m := byID[b.id]
		if m == nil || named[b.key] || skip[b.id] {
			continue
		}
		read := sources[b.id]
		if read.Key == "" {
			read = manifest.ManifestSource{Bucket: bucket, Key: b.key[:len(b.key)-len(preCompactBackupSuffix)]}
		}
		at := fmt.Sprintf("s3://%s/%s (LastModified %s)", bucket, b.key, b.stored.UTC().Format(time.RFC3339))
		if m.PreviousManifestID != "" {
			notes = append(notes, fmt.Sprintf("⚠️  The backup %s, which a prune stores first beside a version it "+
				"compacts, is beside version %s, which this prune doesn't compact, so prune exits 1: another prune is "+
				"compacting the version, or one left the backup. While it is there no prune compacts the version, and "+
				"a writer that can't read its manifests takes it for compacted. %s.", at, b.id,
				leftoverBackupAdvice(bucket, read.Key, b.key, read.ETag)))
			continue
		}
		head, err := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(b.key)})
		switch {
		case manifest.IsNotFound(err):
			continue
		case err != nil:
			return nil, fmt.Errorf("read s3://%s/%s: %w", bucket, b.key, err)
		case head.Metadata[compactionMetaKey] == compactionChecked:
			continue
		}
		pin := backupPin{of: b.id, key: b.key, manifestKey: read.Key, manifestETag: read.ETag, stored: b.stored}
		notes = append(notes, fmt.Sprintf("⚠️  The backup %s, which a prune leaves beside the version it compacts "+
			"until it has checked the compaction, is beside version %s, and records no check, so prune exits 1. %s",
			at, b.id, interruptedCompactionAdvice(bucket, pin)))
	}
	return notes, nil
}

// sayBackups says on w what backupNotes says of backups, for a prune of
// members in bucket as p plans it, and reports whether it
// said any: past the backups that keep a version, p.pinned, which printPins
// says, and those beside a version p.plan compacts, which are said where
// they stop it, or removes.
func sayBackups(ctx context.Context, w io.Writer, s3Client *s3.Client, bucket string, backups []listedBackup,
	members []*manifest.Manifest, sources map[string]manifest.ManifestSource, p prunePlanned) (bool, error) {
	named := make(map[string]bool, len(p.pinned))
	for _, m := range p.pinned {
		named[p.pins[m.UploadID].key] = true
	}
	skip := make(map[string]bool, len(p.plan.CompactIDs)+len(p.plan.Prune))
	for _, id := range p.plan.CompactIDs {
		skip[id] = true
	}
	for _, m := range p.plan.Prune {
		skip[m.UploadID] = true
	}
	notes, err := backupNotes(ctx, s3Client, bucket, backups, members, sources, named, skip)
	if err != nil {
		return false, fmt.Errorf("unable to read the backups beside the kept versions, so nothing was changed: %w", err)
	}
	for _, n := range notes {
		_, _ = fmt.Fprintln(w, terminalSafe(n))
	}
	return len(notes) > 0, nil
}
