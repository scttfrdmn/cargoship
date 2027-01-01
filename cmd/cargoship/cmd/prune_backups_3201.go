package cmd

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// prunePlanned is the plan of a prune (planPrune), with the backups that
// keep a version it would otherwise remove (pins, by the version kept; of
// them, pinned), and its census of the backups its listing found (census).
type prunePlanned struct {
	plan   *manifest.PrunePlan
	pins   map[string]backupPin
	pinned []*manifest.Manifest
	census *backupCensus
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
// ID), that keeps the keepLast newest, and takes the census of backups, its
// listing's (takeCensus), which the prune says once it is done.
//
// #1858 review round 3: and the versions that the backup of a compaction
// that may still be undone builds on, read after the manifests. Its undo
// chains the compacted version to them again. #2802: read before the plan,
// which is made once, with them. A plan made first without them returned
// its refusal, as of a compaction of a version whose parent a backup pins,
// which the plan with them doesn't make, and the pins were never read.
func planPrune(ctx context.Context, s3Client *s3.Client, bucket, prefix string, keepLast int,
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
	p.census = takeCensus(ctx, s3Client, bucket, backups, censusOf{members: byUploadID(members), all: byUploadID(all),
		removed: byUploadID(p.plan.Prune), sources: sources, fetch: fetch})
	return p, nil
}

// printPinned says on w each version of p.pinned, which the prune keeps
// though its plan would remove it, as a backup beside a compaction it keeps
// builds on it (#1858 review round 4), with the backup, which the census
// then doesn't say again (backupCensus.named).
func printPinned(w io.Writer, bucket string, p prunePlanned) {
	for _, m := range p.pinned {
		pin := p.pins[m.UploadID]
		p.census.named(pin.key)
		_, _ = fmt.Fprintf(w, "⚠️  Keep: version %s too, which this prune would remove, so prune "+
			"exits 1: the backup %s, which a prune leaves beside the version it compacts until it has checked "+
			"the compaction, builds on it, so the compaction of version %s may still be undone onto it. %s\n",
			m.UploadID, pin.String(bucket), pin.of, interruptedCompactionAdvice(bucket, pin))
	}
}

// censusOf is what a census (takeCensus) tells the version a backup is
// beside by: the dataset's versions (members) and the plan's removed ones
// (removed), and every upload listed (all), by upload ID, with the object
// each manifest was read from (sources), and fetch, which tells an upload's
// dataset.
type censusOf struct {
	members, all, removed map[string]*manifest.Manifest
	sources               map[string]manifest.ManifestSource
	fetch                 manifest.ChainFetcher
}

// backupCensus is a prune's census of the backups its listing found
// (takeCensus): a note of each, by its key, in listing order, said once
// the prune is done (say), but for the keys another message of the prune
// named (named, namedIn). It is taken once the prune has made its plan
// (planPrune), as a note says whether the plan removes the version a backup
// is beside: a prune refused before then takes none, and names no backup
// (the #3201 review, round 6).
type backupCensus struct {
	bucket string
	keys   []string
	notes  map[string]string
	said   map[string]bool
}

// takeCensus notes each of backups, the .pre-compact.bak objects a prune's
// listing found under either uploads prefix (listUploadKeys), in bucket, by
// what is so of it: its key and LastModified, the version it is beside, by
// upload ID, and that version's kind, and the manifest of it prune read,
// with its ETag (versionNote). One whose HEAD records that its compaction
// is checked, at either key, isn't noted, nor one gone by then.
//
// The #3201 review, round 5: a note states those facts, and nothing a
// prune or a writer does because of the backup. Rounds 2 to 4 said what
// the backup stops, or keeps, and each time it was false of some backup:
// at the legacy key, a compaction doesn't stop on it, and the prune that
// compacted its version has already removed the versions it builds on.
// Nor is a backup left out by the version it is beside: one beside a
// version the prune compacts, at the legacy key, stops nothing, and was
// never said. What to do with a backup is said where it stops the prune,
// with its advice (leftoverBackupAdvice). A note is said once the prune is
// done (say), so it says the manifest as prune read it, which a compaction
// may since have replaced. Round 6: it is taken once the prune has made its
// plan (planPrune), and a prune refused before then takes none.
func takeCensus(ctx context.Context, s3Client *s3.Client, bucket string, backups []listedBackup,
	of censusOf) *backupCensus {
	c := &backupCensus{bucket: bucket, notes: make(map[string]string, len(backups)), said: map[string]bool{}}
	for _, b := range backups {
		at := fmt.Sprintf("s3://%s/%s (LastModified %s)", bucket, b.key, b.stored.UTC().Format(time.RFC3339))
		head, err := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(b.key)})
		switch {
		case manifest.IsNotFound(err), err == nil && head.Metadata[compactionMetaKey] == compactionChecked:
			continue
		case err != nil:
			c.note(b.key, fmt.Sprintf("ℹ️  The backup %s is beside %s A HEAD of the backup failed: %v.", at,
				of.versionNote(ctx, bucket, b), err))
			continue
		}
		c.note(b.key, fmt.Sprintf("ℹ️  The backup %s is beside %s", at, of.versionNote(ctx, bucket, b)))
	}
	return c
}

// versionNote says which version the backup b in bucket is beside, by
// upload ID, and its kind: one of this dataset, or of another, and one the
// prune's plan removes; and the manifest of it prune read, with its ETag,
// and whether that built on the version before it or was self-contained,
// as a compaction is, and a dataset's first version, by whether it records
// a previous_manifest_id. Of an upload prune listed no manifest of, it
// says so.
func (of censusOf) versionNote(ctx context.Context, bucket string, b listedBackup) string {
	m := of.all[b.id]
	if m == nil {
		return fmt.Sprintf("upload %s, of which prune listed no manifest.", b.id)
	}
	which := ""
	switch {
	case of.removed[b.id] != nil:
		which = ", which the prune's plan removes"
	case of.members[b.id] == nil:
		id, err := manifest.DatasetIDOf(ctx, m, of.fetch)
		if err != nil {
			id = m.UploadID
		}
		which = ", of dataset " + id + ", not this one"
	}
	kind := "was self-contained (it records no previous_manifest_id)"
	if m.PreviousManifestID != "" {
		kind = "built on the version before it (it records a previous_manifest_id)"
	}
	read := of.sources[b.id]
	return fmt.Sprintf("version %s%s. Its manifest, s3://%s/%s, which prune read %s, %s.", b.id, which, bucket,
		read.Key, prunedReadETag(read.ETag), kind)
}

// note keeps text, the note of the backup at key.
func (c *backupCensus) note(key, text string) {
	c.keys = append(c.keys, key)
	c.notes[key] = text
}

// named records that another message of the prune named the backup at key,
// so the census doesn't say it again (the #3201 review, round 5, skips by
// key alone).
func (c *backupCensus) named(key string) {
	if c != nil {
		c.said[key] = true
	}
}

// namedIn records as named each backup whose URL err's text holds: the
// error the prune ends with, where a backup stopped it, as a compaction
// stops on one at its key (leftoverBackupError), or where a backup keeps
// a version it would remove once it has compacted (keptChainsRefusal).
func (c *backupCensus) namedIn(err error) {
	if c == nil || err == nil {
		return
	}
	for _, key := range c.keys {
		if strings.Contains(err.Error(), "s3://"+c.bucket+"/"+key) {
			c.said[key] = true
		}
	}
}

// say says on w, once the prune is done, with *err, the error it ends
// with, or nil, the note of each backup of c that no other message of the
// prune named (named, namedIn). It asks for nothing, and changes nothing
// prune does, its exit code included. A prune says it only once it has
// made its plan, which takes c (planPrune): one refused before then says
// none (the #3201 review, round 6).
func (c *backupCensus) say(w io.Writer, err *error) {
	if c == nil {
		return
	}
	c.namedIn(*err)
	for _, key := range c.keys {
		if !c.said[key] {
			_, _ = fmt.Fprintln(w, terminalSafe(c.notes[key]))
		}
	}
}

// prunedReadETag says the ETag S3 gave the manifest prune read, etag, in the form
// readCheck names it: `with the ETag "…"`, or that it gave none.
func prunedReadETag(etag string) string {
	if !manifest.ETagGiven(etag) {
		return "with no ETag, as S3 gave none"
	}
	return fmt.Sprintf("with the ETag \"%s\"", manifest.ETagValue(etag))
}
