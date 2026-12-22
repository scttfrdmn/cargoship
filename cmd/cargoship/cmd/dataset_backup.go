package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// setBackupSSE gives in, prune's CopyObject of a manifest (stored at key) to
// its .pre-compact.bak, the manifest's encryption (#1086). A copy without SSE
// fields gets the bucket default, not the source's, so the backup of a
// manifest stored SSE-KMS under the upload's --kms-key-id landed under SSE-S3.
// It uses sse, how the manifest was stored when prune read it, with its
// algorithm and Bucket Key setting (#2614 review: a dataset stored with
// aws:kms:dsse or a Bucket Key had its backup stored with neither), SSE-S3
// as well (the #2638 review, round 3): the backup was stored as the
// compaction is, under the key its data was found under, so a manifest a
// read refuses, stored outside KMS and compacted with
// --trust-plaintext-manifest, had a backup that read as genuine with no
// flag once put back in its place. A zero sse takes the source object's own
// KMS key, and a source with none keeps the bucket default.
func setBackupSSE(ctx context.Context, s3Client *s3.Client, bucket, key string, sse manifest.StoredSSE,
	in *s3.CopyObjectInput) error {
	if sse.Algorithm == types.ServerSideEncryptionAes256 {
		in.ServerSideEncryption = types.ServerSideEncryptionAes256
		in.SSEKMSKeyId, in.BucketKeyEnabled = nil, nil
		return nil
	}
	if sse.KMS() {
		in.ServerSideEncryption = sse.Algorithm
		in.SSEKMSKeyId = nil
		if sse.KMSKeyID != "" {
			in.SSEKMSKeyId = aws.String(sse.KMSKeyID)
		}
		in.BucketKeyEnabled = nil
		if sse.BucketKey {
			in.BucketKeyEnabled = aws.Bool(true)
		}
		return nil
	}
	head, err := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		return fmt.Errorf("read the manifest's encryption before backing it up: %w", err)
	}
	switch head.ServerSideEncryption {
	case types.ServerSideEncryptionAwsKms, types.ServerSideEncryptionAwsKmsDsse:
		in.ServerSideEncryption = head.ServerSideEncryption
		in.SSEKMSKeyId = head.SSEKMSKeyId
		in.BucketKeyEnabled = head.BucketKeyEnabled
	}
	return nil
}

// compactionMetaKey is the metadata key by which a .pre-compact.bak records,
// with the value compactionChecked, that the prune that made it checked its
// compaction, and found it good (#1858 review round 3): the compaction
// stands, and the backup is no longer the version's way back. Until then
// that prune may undo the compaction, which chains the version to the
// versions the backup builds on again, so another prune keeps them
// (backupChains). #1858 review round 4: so does a backup whose compaction
// couldn't be checked, or couldn't be undone: it may be the only manifest of
// the version as it was, and the error that left it says to store it
// again. A backup a release before v0.52.0 made records nothing.
const (
	compactionMetaKey = "cargoship-compaction"
	compactionChecked = "checked"
)

// markCompactionChecked records on the backup at bakKey that its compaction
// is checked, and won't be undone (compactionMetaKey), by a copy of the
// backup onto itself with that metadata, the headers of the manifest it is a
// copy of, and its encryption (setBackupSSE, of sse, how that manifest was
// stored when prune read it: the #2638 review, round 3). etag is the backup's, as the compaction made it. warn gets the
// warning when it can't.
func markCompactionChecked(ctx context.Context, warn io.Writer, s3Client *s3.Client, bucket, bakKey, etag string,
	sse manifest.StoredSSE) {
	in := &s3.CopyObjectInput{
		Bucket:            aws.String(bucket),
		Key:               aws.String(bakKey),
		CopySource:        aws.String(bucket + "/" + bakKey),
		MetadataDirective: types.MetadataDirectiveReplace,
		Metadata:          map[string]string{compactionMetaKey: compactionChecked},
		ContentType:       aws.String("application/json"),
		ContentEncoding:   aws.String("gzip"),
	}
	if etag != "" {
		in.CopySourceIfMatch = aws.String(etag)
	}
	err := setBackupSSE(ctx, s3Client, bucket, bakKey, sse, in)
	if err == nil {
		_, err = s3Client.CopyObject(ctx, in)
	}
	if err != nil {
		_, _ = fmt.Fprintf(warn, "Warning: couldn't record on s3://%s/%s, the backup of a compaction, that prune is done "+
			"checking the compaction: %v. While it doesn't, a prune keeps the versions it builds on\n", bucket, bakKey, err)
	}
}

// markCheckedAdvice says how to record by hand on the backup at bakKey that
// its compaction is checked, as markCompactionChecked does, so a prune no
// longer keeps the versions it builds on, and to keep the backup where it is
// (the review of #2665, round 6, finding 1). Prune's advice was to copy it
// elsewhere and delete it. A compaction before v0.55.0 records nowhere else
// that it is one (manifest.Manifest.Compaction), and once its backup was
// gone, a balance took one whose merged entries are in a layout it doesn't
// recognize for wholly its own, and deleted chunks a merged version names
// (manifest.NoteCompactionBackup).
func markCheckedAdvice(bucket, bakKey string) string {
	segments := strings.Split(bakKey, "/")
	for i, seg := range segments {
		segments[i] = url.PathEscape(seg)
	}
	return fmt.Sprintf("record on the backup that its compaction is checked, as prune does once its check passes, and "+
		"keep it where it is: balance reads it to tell that the version is a compaction, which lists other versions' "+
		"entries (`aws s3api copy-object --bucket %s --key %s --copy-source %s --metadata-directive REPLACE "+
		"--metadata %s=%s --content-type application/json --content-encoding gzip`, adding the "+
		"--server-side-encryption and --ssekms-key-id that `aws s3api head-object --bucket %s --key %s` shows, if it "+
		"is SSE-KMS)", shellArg(bucket), shellArg(bakKey), shellArg(bucket+"/"+strings.Join(segments, "/")),
		compactionMetaKey, compactionChecked, shellArg(bucket), shellArg(bakKey))
}

// pendingBackup is a .pre-compact.bak that doesn't record that its
// compaction is checked: the manifest it is a copy of, its key, and when it
// was stored, which is when its compaction began.
type pendingBackup struct {
	m      *manifest.Manifest
	key    string
	stored time.Time
}

// pendingBackupsOf returns the backups beside the manifest of version id
// under prefix that don't record that their compaction is checked
// (compactionMetaKey). A compaction backs up a manifest.json.gz only.
//
// #1858 review round 4: it looks beside both of the keys a version's
// manifest may have, the normalized one and the one a release before #1012
// used ("<prefix>//uploads/…"): a release before v0.52.0 stored the
// compaction of a version read from the latter at the former, and left its
// backup beside the original. Each backup's HEAD is read first, as its
// metadata is there, and its GET only when it doesn't record the check: a
// backup a lifecycle rule moved to an archive storage class can't be read by
// a GET until it is restored, and stopped every prune. One that doesn't
// record it, and can't be read, still stops the prune: the error says how to
// get past it.
func pendingBackupsOf(ctx context.Context, s3Client *s3.Client, bucket, prefix, id string) ([]pendingBackup, error) {
	var out []pendingBackup
	for _, base := range manifest.UploadsPrefixes(prefix) {
		key := base + id + "/" + manifest.ManifestFileNameGZ + preCompactBackupSuffix
		head, err := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		switch {
		case manifest.IsNotFound(err):
			continue
		case err != nil:
			return nil, fmt.Errorf("read s3://%s/%s: %w", bucket, key, err)
		case head.Metadata[compactionMetaKey] == compactionChecked:
			continue
		}
		m, err := readPendingBackup(ctx, s3Client, bucket, key, head)
		if err != nil {
			return nil, err
		}
		if m != nil {
			// #2139 review of 374d890b, H1: marked as the manifest package's
			// reads mark one moved from a rooted prefix.
			_, _ = manifest.HeldRooted(ctx, s3Client, bucket, prefix, m)
			out = append(out, pendingBackup{m: m, key: key, stored: aws.ToTime(head.LastModified)})
		}
	}
	return out, nil
}

// readPendingBackup reads the manifest the backup at key, whose HEAD is
// head, is a copy of, or nil when the backup records by then that its
// compaction is checked, or is gone (#1858 review round 5): an undo removes
// it once it is stored, and the check that a kept version's manifest is the
// one listed, before any delete, finds the undo.
func readPendingBackup(ctx context.Context, s3Client *s3.Client, bucket, key string, head *s3.HeadObjectOutput) (*manifest.Manifest, error) {
	got, err := s3Client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if manifest.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		if class, ok := archivedBackup(head, err); ok {
			return nil, fmt.Errorf("read s3://%s/%s: %w. The backup is in %s, which S3 serves no GET of until it is "+
				"restored, and it doesn't record that its compaction is checked, so prune can't tell which versions it "+
				"builds on: restore it (S3 RestoreObject), then run prune again. Don't delete it: balance reads it to "+
				"tell that the version is a compaction, which lists other versions' entries",
				bucket, key, err, class)
		}
		return nil, fmt.Errorf("read s3://%s/%s: %w", bucket, key, err)
	}
	defer func() { _ = got.Body.Close() }()
	if got.Metadata[compactionMetaKey] == compactionChecked {
		return nil, nil // the prune that made it recorded its check since the HEAD
	}
	data, err := io.ReadAll(io.LimitReader(got.Body, manifest.MaxManifestObjectBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read s3://%s/%s: %w", bucket, key, err)
	}
	if int64(len(data)) > manifest.MaxManifestObjectBytes {
		err = fmt.Errorf("it exceeds %d bytes", manifest.MaxManifestObjectBytes)
	}
	var m *manifest.Manifest
	if err == nil {
		m, err = manifest.FromJSONAuto(data)
	}
	if err != nil {
		return nil, fmt.Errorf("s3://%s/%s, which a prune leaves beside a version it compacts, isn't a manifest prune can "+
			"read (%w), so which versions it builds on can't be told: %s, then run prune again",
			bucket, key, err, markCheckedAdvice(bucket, key))
	}
	return m, nil
}

// archivedBackup reports whether err, the error of a GET of a backup whose
// HEAD is head, is S3's answer for an object in an archive storage class
// that isn't restored (403 InvalidObjectState), and names where the backup
// is, from head.
func archivedBackup(head *s3.HeadObjectOutput, err error) (string, bool) {
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) || apiErr.ErrorCode() != "InvalidObjectState" {
		return "", false
	}
	switch {
	case head.ArchiveStatus != "":
		return fmt.Sprintf("the %s tier of the %s storage class", head.ArchiveStatus, head.StorageClass), true
	case head.StorageClass != "":
		return fmt.Sprintf("the %s storage class", head.StorageClass), true
	}
	return "an archive storage class", true
}

// backupPin is a version that the backup at key, stored at stored, of a
// compaction of version of that may still be undone, builds on. manifestKey
// is where of's manifest is read from.
type backupPin struct {
	of, key, manifestKey string
	stored               time.Time
}

// String says which backup p is, and when it was stored.
func (p backupPin) String(bucket string) string {
	return fmt.Sprintf("s3://%s/%s (LastModified %s)", bucket, p.key, p.stored.UTC().Format(time.RFC3339))
}

// interruptedCompactionAdvice says when a prune leaves the backup of pin
// that doesn't record its check, and what to do with it when no prune is
// running (#1858 review round 4). The compaction is good when every object
// it names is stored, which the run that follows checks before it deletes
// anything; when one isn't, the backup is the version as it was.
func interruptedCompactionAdvice(bucket string, pin backupPin) string {
	return fmt.Sprintf("A prune leaves such a backup while it runs, and for good when it is interrupted, when it can't "+
		"check its compaction or record that it did, or when it can't undo it (that prune says so); a release before "+
		"v0.52.0 records no check. If no prune is running (the backup's LastModified is when its compaction began), "+
		"%s, then run prune again. If prune then finds that version %s names a data object that isn't stored, store "+
		"the backup at s3://%s/%s again: it is that version's manifest from before the compaction. The version then "+
		"isn't compacted, and its manifest is a copy of the backup, so delete the backup: until then a prune doesn't "+
		"compact the version.", markCheckedAdvice(bucket, pin.key), pin.of, bucket, pin.manifestKey)
}

// backupChains returns, by upload ID, the versions among byID that a
// pending backup (pendingBackupsOf) beside any of from, self-contained
// versions, builds on (#1858 review round 3). A version with a pending
// backup builds on the backup's chain too: the prune that compacted it may
// still undo the compaction, and chain it to those versions again. The
// chain is followed through byID, and at each self-contained version on it,
// through that version's pending backups too. A version in skip, compacted
// and checked by the prune asking, has none. sources are where byID was
// read from, by upload ID. Backups are read after the manifests they are
// beside: a compaction makes its backup before it writes, and removes it
// only after it has checked or undone the compaction.
func backupChains(ctx context.Context, s3Client *s3.Client, bucket, prefix string, from []*manifest.Manifest,
	byID map[string]*manifest.Manifest, sources map[string]manifest.ManifestSource, skip map[string]bool) (map[string]backupPin, error) {
	pins := map[string]backupPin{}
	read := map[string]bool{}
	var queue []string
	for _, m := range from {
		if m.PreviousManifestID == "" {
			queue = append(queue, m.UploadID)
		}
	}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if read[id] || skip[id] {
			continue
		}
		read[id] = true
		baks, err := pendingBackupsOf(ctx, s3Client, bucket, prefix, id)
		if err != nil {
			return nil, err
		}
		manifestKey := sources[id].Key
		if manifestKey == "" {
			manifestKey = manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)
		}
		for _, bak := range baks {
			for cur := bak.m.PreviousManifestID; cur != ""; {
				m, listed := byID[cur]
				if _, seen := pins[cur]; seen || !listed {
					break
				}
				pins[cur] = backupPin{of: id, key: bak.key, manifestKey: manifestKey, stored: bak.stored}
				if m.PreviousManifestID == "" {
					queue = append(queue, cur)
				}
				cur = m.PreviousManifestID
			}
		}
	}
	return pins, nil
}

// pinnedVersions returns the versions of pruned that pins names, in order.
func pinnedVersions(pruned []*manifest.Manifest, pins map[string]backupPin) []*manifest.Manifest {
	var out []*manifest.Manifest
	for _, m := range pruned {
		if _, ok := pins[m.UploadID]; ok {
			out = append(out, m)
		}
	}
	return out
}

// byUploadID indexes ms by upload ID.
func byUploadID(ms []*manifest.Manifest) map[string]*manifest.Manifest {
	out := make(map[string]*manifest.Manifest, len(ms))
	for _, m := range ms {
		out[m.UploadID] = m
	}
	return out
}

// keptChainsRefusal returns the refusal of a prune of plan to delete
// anything once it has listed the manifests again, after, read from
// sources, or nil (#1858 review round 3). own are the versions the prune
// compacted and checked itself. It refuses when:
//
//   - A kept version, as listed, builds on a version the prune removes:
//     another command stored a manifest of it from before a compaction again,
//     as an undo does. The listing was compared by which versions it holds
//     only, so a prune that had planned while the version was compacted
//     removed the versions it built on again.
//   - The pending backup of a kept self-contained version (backupChains)
//     builds on a version the prune removes: the prune that compacted it may
//     still undo the compaction.
//   - A kept self-contained version's manifest isn't the object listed: an
//     undo between the listing and the backup's read removes the backup,
//     and only the manifest says then what the version builds on.
func keptChainsRefusal(ctx context.Context, s3Client *s3.Client, bucket, prefix string, plan *manifest.PrunePlan,
	after []*manifest.Manifest, sources map[string]manifest.ManifestSource, own map[string]bool) error {
	byID := byUploadID(after)
	kept := make(map[string]bool, len(plan.Keep))
	for _, m := range plan.Keep {
		kept[m.UploadID] = true
	}
	pruned := byUploadID(plan.Prune)
	var self []*manifest.Manifest
	for _, k := range plan.Keep {
		m, ok := byID[k.UploadID]
		if !ok {
			continue
		}
		if p := prunedAncestor(m, kept, pruned, byID); p != nil {
			return fmt.Errorf("refusing to delete anything: version %s, which this prune keeps, builds on version %s, which "+
				"it removes (another command stored a manifest of it from before a compaction again while prune ran, as the "+
				"undo of a compaction does), so nothing was deleted; run prune again to plan against the versions as they "+
				"are now", m.UploadID, p.UploadID)
		}
		if m.PreviousManifestID == "" {
			self = append(self, m)
		}
	}
	pins, err := backupChains(ctx, s3Client, bucket, prefix, self, byID, sources, own)
	if err != nil {
		return fmt.Errorf("refusing to delete anything: the backups beside the kept versions can't be read, so nothing was "+
			"deleted: %w", err)
	}
	if ps := pinnedVersions(plan.Prune, pins); len(ps) > 0 {
		p := ps[0]
		pin := pins[p.UploadID]
		return fmt.Errorf("refusing to delete anything: version %s, which this prune removes, is one that the compaction of "+
			"version %s, which it keeps, may still be undone onto: the backup %s, which a prune leaves beside the "+
			"version it compacts until it has checked the compaction, builds on it. Nothing was deleted. Run prune "+
			"again once that prune is done. %s", p.UploadID, pin.of, pin.String(bucket), interruptedCompactionAdvice(bucket, pin))
	}
	for _, m := range self {
		src := sources[m.UploadID]
		if src.ETag == "" {
			continue // a store that gives no ETag leaves nothing to compare
		}
		head, err := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(src.Key)})
		if err != nil && !manifest.IsNotFound(err) {
			return fmt.Errorf("refusing to delete anything: whether the manifest of version %s, which this prune keeps, is "+
				"still the one listed can't be told, so nothing was deleted: %w", m.UploadID, err)
		}
		if err != nil || aws.ToString(head.ETag) != src.ETag {
			return fmt.Errorf("refusing to delete anything: the manifest of version %s, which this prune keeps, changed while "+
				"prune checked it (another command stored another manifest of it, such as the undo of a compaction), so "+
				"nothing was deleted; run prune again to plan against the versions as they are now", m.UploadID)
		}
	}
	return nil
}
