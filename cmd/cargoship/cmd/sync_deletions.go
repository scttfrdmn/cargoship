package cmd

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// deletionOnlyVersion describes a sync version whose only change is deletions.
type deletionOnlyVersion struct {
	bucket, prefix, region string
	sourcePath, writerID   string
	sourceLink             string // #1359: the link sourcePath was followed from, if any
	previousUploadID       string
	deleted                []string
	datasetID              string
	versionOrdinal         int
	enc                    syncEncryption // #990: as the pipeline would store it
	// foldsCase is what the version it builds on records of how its source
	// compares names (#2297 review). The sync found no file to store, so the
	// source holds that version's names, less the deleted ones, and no new
	// pair of names equal but for case.
	foldsCase *bool
}

// writeDeletionOnlyVersion records a version that stores no files and tombstones
// v.deleted, chained to its predecessor (#1018). A `--track-deletes` cycle whose
// only change was deletions used to record nothing, so restoring "latest"
// brought the deleted files back until something else changed. The pipeline
// can't write this version: to its scanner an empty include list means "upload
// everything", so the manifest is written directly. It returns the manifest
// object stored, as S3 reported it, too (#1830). A write that failed is
// settled by what is stored at its key (settleDeletionOnlyWrite, #1933); when
// that can't be told, it returns the version with the error, a
// *pipeline.ManifestUnconfirmedError, since the version may exist.
func writeDeletionOnlyVersion(ctx context.Context, client *s3.Client, v deletionOnlyVersion) (*manifest.Manifest,
	*manifest.ObjectStamp, error) {
	if v.previousUploadID == "" {
		return nil, nil, fmt.Errorf("record deletions: there is no previous version to delete from")
	}
	id, err := manifest.NewUploadID(time.Now())
	if err != nil {
		return nil, nil, err
	}
	// #1436: an ID already in use is refused, before and as the manifest is written.
	if err := manifest.RefuseUsedUploadID(ctx, client, v.bucket, v.prefix, id); err != nil {
		return nil, nil, fmt.Errorf("record deletions: %w", err)
	}
	// #1803 review round 2: the root recorded as the pipeline records it.
	b, err := manifest.NewBuilder(id, recordedRoot(v.sourcePath), v.bucket, v.prefix, v.region)
	if err != nil {
		return nil, nil, fmt.Errorf("record deletions: %w", err)
	}
	b.SetSyncInfo(manifest.SyncTypeIncremental, v.previousUploadID)
	b.SetDeletedPaths(v.deleted)
	b.SetTrackDeletes(true) // #1757: only a sync that tracks deletes records one
	b.SetDatasetInfo(v.datasetID, v.versionOrdinal)
	b.SetWriterID(v.writerID)
	b.SetSourceLink(filepath.ToSlash(v.sourceLink)) // #1359
	// #2297 review: so verify of it compares names as its source does. It
	// recorded nothing, and verify of the dataset compared them exactly.
	b.SetSourceFoldsCase(v.foldsCase)
	// #990: SSE-KMS under the data key, and envelope-encrypted when the sync
	// encrypts its manifests, like every other version of the dataset.
	b.SetEncryption(v.enc.kmsKeyID, v.enc.encryptManifest)
	m := b.Finalize()
	if v.enc.encryptManifest {
		m.Encryption.ManifestKMSKeyID = v.enc.kmsKeyID
	}
	var sent manifest.SentObject
	var attempts pipeline.WriteAttempts // #3136: how S3 answered each attempt of the write
	if werr := m.UploadToS3WithEncryption(ctx, attempts.Client(client), v.enc.manifestKMS(), true, manifest.CreateOnly(),
		manifest.RecordSent(&sent)); werr != nil {
		switch err := settleDeletionOnlyWrite(ctx, client, &sent, attempts.RefusedEach(), werr); {
		case errors.As(err, new(*pipeline.ManifestUnconfirmedError)):
			return m, nil, err // the version may exist
		case err != nil:
			return nil, nil, err
		}
	}
	if stamp, ok := sent.Stamp(); ok {
		return m, &stamp, nil
	}
	return m, nil, nil
}

// deletionReadBackTimeout bounds the read-back of a deletion-only version's
// manifest, as the pipeline bounds its final manifest's (#1622).
const deletionReadBackTimeout = 30 * time.Second

// settleDeletionOnlyWrite settles a deletion-only version whose manifest
// write, of sent, failed with werr, as the pipeline settles its final
// manifest's (#1622, #1933). Such a write can have stored the manifest all
// the same: S3 stored an attempt, and the response to it and to every retry
// was lost. It used to fail with "record deletions: <err>" whatever was
// stored, so a version S3 had recorded failed its sync, and one that may be
// stored wasn't said to be. By what is at the key:
//
//   - This version's manifest: nil, since the version is recorded. Its ETag
//     is in sent, so the write has a Stamp.
//   - It can't be told: a *pipeline.ManifestUnconfirmedError, which says the
//     manifest may or may not be stored.
//   - Nothing, when S3 refused each attempt of the write: an error that says
//     no manifest was written.
//   - Nothing yet, when S3 got an attempt it didn't refuse (#3136): a
//     *pipeline.ManifestUnconfirmedError with no ReadErr, since that attempt
//     can still be stored, and the version with it.
//   - Another upload's manifest (#1436): manifest.ErrManifestExists.
//
// refusedEach is whether S3 refused each request the write sent
// (pipeline.WriteAttempts.RefusedEach), as the pipeline settles its final
// manifest's write by it. The key isn't read when the write settled it: it
// sent nothing, S3 refused it (pipeline.WriteRefused) at each attempt, or
// its own check found another upload's manifest there (sent.Taken). A
// writer that may not read its manifests would otherwise say a refused
// write may be stored. The key is read on a context the caller's cancel
// didn't reach (#1439).
func settleDeletionOnlyWrite(ctx context.Context, client manifest.ObjectGetter, sent *manifest.SentObject,
	refusedEach bool, werr error) error {
	notStored := fmt.Errorf("record deletions: no manifest was written, so the deletions aren't recorded: %w", werr)
	if sent.Key == "" || sent.Taken || (refusedEach && pipeline.WriteRefused(werr)) {
		return notStored
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deletionReadBackTimeout)
	defer cancel()
	ours, rerr := sent.Stored(rctx, client)
	switch {
	case rerr == nil && ours:
		return nil
	case rerr == nil:
		return fmt.Errorf("record deletions: %w: s3://%s/%s (the write failed: %w)", manifest.ErrManifestExists,
			sent.Bucket, sent.Key, werr)
	case manifest.IsNotFound(rerr) && refusedEach:
		return notStored
	case manifest.IsNotFound(rerr):
		rerr = nil // #3136: nothing there yet, but an attempt S3 didn't refuse can still be stored
	}
	return fmt.Errorf("record deletions: %w",
		&pipeline.ManifestUnconfirmedError{Bucket: sent.Bucket, Key: sent.Key, WriteErr: werr, ReadErr: rerr,
			Sent: sent.Expected()})
}
