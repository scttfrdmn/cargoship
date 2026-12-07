package cmd

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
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
}

// writeDeletionOnlyVersion records a version that stores no files and tombstones
// v.deleted, chained to its predecessor (#1018). A `--track-deletes` cycle whose
// only change was deletions used to record nothing, so restoring "latest"
// brought the deleted files back until something else changed. The pipeline
// can't write this version: to its scanner an empty include list means "upload
// everything", so the manifest is written directly. It returns the manifest
// object stored, as S3 reported it, too (#1830).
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
	// #990: SSE-KMS under the data key, and envelope-encrypted when the sync
	// encrypts its manifests, like every other version of the dataset.
	b.SetEncryption(v.enc.kmsKeyID, v.enc.encryptManifest)
	m := b.Finalize()
	if v.enc.encryptManifest {
		m.Encryption.ManifestKMSKeyID = v.enc.kmsKeyID
	}
	var sent manifest.SentObject
	if err := m.UploadToS3WithEncryption(ctx, client, v.enc.manifestKMS(), true, manifest.CreateOnly(),
		manifest.RecordSent(&sent)); err != nil {
		return nil, nil, fmt.Errorf("record deletions: %w", err)
	}
	if stamp, ok := sent.Stamp(); ok {
		return m, &stamp, nil
	}
	return m, nil, nil
}
