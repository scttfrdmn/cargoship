package cmd

import (
	"context"
	"fmt"
	"io"
	"path"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// setBackupSSE gives in, prune's CopyObject of manifest m (stored at key) to
// its .pre-compact.bak, the manifest's encryption (#1086). A copy without SSE
// fields gets the bucket default, not the source's, so the backup of a
// manifest stored SSE-KMS under the upload's --kms-key-id landed under SSE-S3.
// It uses the upload's data key when m records one, as the manifest itself is
// written (#1016), else the source object's own KMS key; a manifest with
// neither keeps the bucket default.
func setBackupSSE(ctx context.Context, s3Client *s3.Client, bucket, key string, m *manifest.Manifest, in *s3.CopyObjectInput) error {
	if m.Encryption != nil && m.Encryption.DataKMSKeyID != "" {
		in.ServerSideEncryption = types.ServerSideEncryptionAwsKms
		in.SSEKMSKeyId = aws.String(m.Encryption.DataKMSKeyID)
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
// with the value compactionChecked, that the prune that made it is done
// checking its compaction (#1858 review round 3). Until then that prune may
// undo the compaction, which chains the version to the versions the backup
// builds on again, so another prune keeps them (backupChains). A backup a
// release before v0.52.0 made records nothing, and counts as one whose
// compaction may still be undone.
const (
	compactionMetaKey = "cargoship-compaction"
	compactionChecked = "checked"
)

// markCompactionChecked records on the backup at bakKey that its compaction
// is checked, and won't be undone (compactionMetaKey), by a copy of the
// backup onto itself with that metadata, the headers of the manifest it is a
// copy of, and its encryption (setBackupSSE, of m, the manifest compacted).
// etag is the backup's, as the compaction made it. warn gets the warning
// when it can't.
func markCompactionChecked(ctx context.Context, warn io.Writer, s3Client *s3.Client, bucket, bakKey, etag string, m *manifest.Manifest) {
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
	err := setBackupSSE(ctx, s3Client, bucket, bakKey, m, in)
	if err == nil {
		_, err = s3Client.CopyObject(ctx, in)
	}
	if err != nil {
		_, _ = fmt.Fprintf(warn, "Warning: couldn't record on s3://%s/%s, the backup of a compaction, that prune is done "+
			"checking the compaction: %v. While it doesn't, a prune keeps the versions it builds on\n", bucket, bakKey, err)
	}
}

// pendingBackupOf returns the manifest backed up at the .pre-compact.bak
// beside the manifest of version id, read from src, and the backup's key,
// when the backup doesn't record that its compaction is checked
// (compactionMetaKey), or nil when there is none or it does. A compaction
// backs up a manifest.json.gz only.
func pendingBackupOf(ctx context.Context, s3Client *s3.Client, bucket, prefix, id string, src manifest.ManifestSource) (*manifest.Manifest, string, error) {
	key := src.Key
	if key == "" {
		key = manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)
	}
	if path.Base(key) != manifest.ManifestFileNameGZ {
		return nil, "", nil
	}
	key += preCompactBackupSuffix
	out, err := s3Client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	switch {
	case manifest.IsNotFound(err):
		return nil, "", nil
	case err != nil:
		return nil, "", fmt.Errorf("read s3://%s/%s: %w", bucket, key, err)
	}
	defer func() { _ = out.Body.Close() }()
	if out.Metadata[compactionMetaKey] == compactionChecked {
		return nil, "", nil
	}
	data, err := io.ReadAll(io.LimitReader(out.Body, manifest.MaxManifestObjectBytes+1))
	if err == nil && int64(len(data)) > manifest.MaxManifestObjectBytes {
		err = fmt.Errorf("it exceeds %d bytes", manifest.MaxManifestObjectBytes)
	}
	var m *manifest.Manifest
	if err == nil {
		m, err = manifest.FromJSONAuto(data)
	}
	if err != nil {
		return nil, "", fmt.Errorf("read s3://%s/%s: %w", bucket, key, err)
	}
	return m, key, nil
}

// interruptedCompactionAdvice says what to do with the backup that doesn't
// record its check, beside version id, when no prune is running. The
// compaction is good when every object it names is stored, which the run
// that follows checks before it deletes anything; when one isn't, a
// version it merged was rewritten, and the backup is the version as it was.
func interruptedCompactionAdvice(id string) string {
	return fmt.Sprintf("If no prune is running, one was interrupted: copy that backup elsewhere and delete it, then run "+
		"prune again; if prune then finds that version %s names an object that isn't stored, store the copy as its "+
		"manifest again.", id)
}

// backupPin is a version that the backup at key, of a compaction of version
// of that may still be undone, builds on.
type backupPin struct{ of, key string }

// backupChains returns, by upload ID, the versions among byID that the
// pending backup (pendingBackupOf) beside any of from, self-contained
// versions, builds on (#1858 review round 3). A version with a pending
// backup builds on the backup's chain too: the prune that compacted it may
// still undo the compaction, and chain it to those versions again. The
// chain is followed through byID, and at each self-contained version on it,
// through that version's pending backup too. A version in skip, compacted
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
		bak, key, err := pendingBackupOf(ctx, s3Client, bucket, prefix, id, sources[id])
		if err != nil {
			return nil, err
		}
		if bak == nil {
			continue
		}
		for cur := bak.PreviousManifestID; cur != ""; {
			m, listed := byID[cur]
			if _, seen := pins[cur]; seen || !listed {
				break
			}
			pins[cur] = backupPin{of: id, key: key}
			if m.PreviousManifestID == "" {
				queue = append(queue, cur)
			}
			cur = m.PreviousManifestID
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
			"version %s, which it keeps, may still be undone onto: the backup s3://%s/%s, which a prune leaves beside the "+
			"version it compacts until it is done checking the compaction, builds on it. Nothing was deleted. Run prune "+
			"again once that prune is done. %s", p.UploadID, pin.of, bucket, pin.key, interruptedCompactionAdvice(pin.of))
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
