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
// them, pinned).
type prunePlanned struct {
	plan   *manifest.PrunePlan
	pins   map[string]backupPin
	pinned []*manifest.Manifest
}

// result is the result of a prune that went as planned: exit 1 (ErrSilent)
// when a backup kept a version (#1858 review round 4), so a scheduled prune
// doesn't pass over it.
func (p prunePlanned) result() error {
	if len(p.pinned) > 0 {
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
	sayBackups(ctx, w, s3Client, bucket, prefix, backups, members, sources, p)
	return p, nil
}

// backupNotes returns what a prune says of each backup its listing found
// (backups, listUploadKeys) beside a version of the dataset it keeps,
// members: what the backup is, the version it is beside, and the ETag of
// the manifest of the version prune read (sources, by upload ID). A backup
// at a key in named is said elsewhere, where it keeps a version
// (printPins). One beside a version in skip, by upload ID, is too, or goes:
// beside a version the prune compacts, the one at the key its compaction
// stores its own at stops it, and says so (leftoverBackupError; its dry
// run's sayBackupStopsOnExecute), and a compaction is beside one at another
// key, under the legacy uploads prefix (manifest.UploadsPrefixes), once it
// is stored; and beside a version it removes, or beside none, a backup is
// beside no version a reader reads once the prune is done.
//
// The #3201 review, round 2: a backup was said only where it kept a version
// or stopped a compaction, so one beside a version that builds on the one
// before it, which the next prune kept and didn't compact, was never said
// again. Each is said now, by every prune and its dry run. One beside a
// compaction is said when it records no check, by its HEAD, as a checked
// one marks the compaction, and stays.
//
// Round 3: and only said. Its advice to delete one, or mark it checked,
// came before the kept chains were judged (pruneTrust.judgeKept), which a
// prune with nothing to prune never judges, so a planted version's ETag
// matched and its backup, the only copy of the genuine one, was to be
// deleted; it named a backup a prune running meanwhile had just stored,
// whose undo then had no copy; and on a store that gives no ETag it had
// prune exit 1 each run, with nothing the user could do. A note asks for
// no write, and prune exits as it would without it. Write advice is where
// a backup stops this prune's own work, as before.
//
// Round 4: what a note says of a backup is true of it at its key. Only one
// at the key a compaction stores its own at, under prefix, stops that
// compaction (storeCompactionBackup's If-None-Match), and only one there is
// one a prune stores first, or leaves until it has checked its compaction.
// Beside a version that builds on its parent, one at another key stops no
// compaction of it, and its note says none. One beside a compaction keeps
// the versions it builds on at either key, as pendingBackupsOf reads both.
func backupNotes(ctx context.Context, s3Client *s3.Client, bucket, prefix string, backups []listedBackup,
	members []*manifest.Manifest, sources map[string]manifest.ManifestSource, named, skip map[string]bool) []string {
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
		version := fmt.Sprintf("version %s, whose manifest s3://%s/%s prune read %s", b.id, bucket, read.Key,
			prunedReadETag(read.ETag))
		stores, leaves, stops := "", "", ""
		if b.key == manifest.UploadKey(prefix, b.id, manifest.ManifestFileNameGZ)+preCompactBackupSuffix {
			stores = ", which a prune stores first beside a version it compacts,"
			leaves = ", which a prune leaves beside the version it compacts until it has checked the compaction,"
			stops = " A prune that compacts this version stops on the backup, and says then what to do with it."
		}
		if m.PreviousManifestID != "" {
			notes = append(notes, fmt.Sprintf("ℹ️  The backup %s%s is beside %s, which builds on the version before "+
				"it.%s", at, stores, version, stops))
			continue
		}
		head, err := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(b.key)})
		switch {
		case manifest.IsNotFound(err):
			continue
		case err != nil:
			notes = append(notes, fmt.Sprintf("ℹ️  The backup %s is beside %s, a compaction, and couldn't be read to "+
				"tell whether it records that its compaction is checked: %v.", at, version, err))
			continue
		case head.Metadata[compactionMetaKey] == compactionChecked:
			continue
		}
		notes = append(notes, fmt.Sprintf("ℹ️  The backup %s%s is beside %s, a compaction, and records no check: "+
			"while it records no check, a prune keeps the versions it builds on (one that would remove such a version "+
			"says so).", at, leaves, version))
	}
	return notes
}

// prunedReadETag says the ETag S3 gave the manifest prune read, etag, in the form
// readCheck names it: `with the ETag "…"`, or that it gave none.
func prunedReadETag(etag string) string {
	if !manifest.ETagGiven(etag) {
		return "with no ETag, as S3 gave none"
	}
	return fmt.Sprintf("with the ETag \"%s\"", manifest.ETagValue(etag))
}

// sayBackups says on w what backupNotes says of backups, for a prune of
// members under prefix in bucket as p plans it: past the backups that keep a version,
// p.pinned, which printPins says, and those beside a version p.plan
// compacts, which are said where they stop it, or removes. It asks for no
// write, and changes nothing prune does (the #3201 review, round 3).
func sayBackups(ctx context.Context, w io.Writer, s3Client *s3.Client, bucket, prefix string, backups []listedBackup,
	members []*manifest.Manifest, sources map[string]manifest.ManifestSource, p prunePlanned) {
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
	for _, n := range backupNotes(ctx, s3Client, bucket, prefix, backups, members, sources, named, skip) {
		_, _ = fmt.Fprintln(w, terminalSafe(n))
	}
}
