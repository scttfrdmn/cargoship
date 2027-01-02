package pipeline

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// errNoSavedProgress is loadResumePartial's error when the upload a resume
// continues saved no partial manifest in S3 (#119).
var errNoSavedProgress = errors.New("no saved progress")

// openUpload takes the lock of the upload's runs under this state directory (#3137)
// and, for a resume (Issue #157), returns the builder of the partial
// manifest the interrupted run saved: nil when it saved none, and the run
// starts a fresh upload (startFresh). The lock is the resumed upload's, or
// the fresh run's own. It holds no lock when it returns an error.
func (p *Pipeline) openUpload(ctx context.Context, config *PipelineConfig) (*manifest.Builder, error) {
	resuming := config.ResumeMode && config.ResumeUploadID != ""
	id := config.UploadID
	if resuming {
		id = config.ResumeUploadID
	}
	if err := p.lockUpload(id); err != nil {
		return nil, err
	}
	if !resuming {
		return nil, nil
	}
	builder, err := p.resumeBuilder(ctx, config)
	if err != nil {
		p.releaseUploadLocks()
		return nil, err
	}
	return builder, nil
}

// resumeBuilder is openUpload's resume, under the upload's lock.
func (p *Pipeline) resumeBuilder(ctx context.Context, config *PipelineConfig) (*manifest.Builder, error) {
	// #904: a completed upload has nothing to resume. Resuming one used to
	// fall through to a fresh upload under the SAME ID, overwriting the
	// finished archive's chunks and manifest.
	if err := refuseCompletedResume(ctx, config.S3Client.(*s3.Client), config.S3Bucket,
		config.S3Prefix, config.ResumeUploadID); err != nil {
		return nil, err
	}
	p.names = resumeNames(config) // #2381 review: read once, for the check below, deleteReplaced and the sweep
	partialManifest, err := loadResumePartial(ctx, config)
	switch {
	case errors.Is(err, errNoSavedProgress):
		// #3251 review, finding 1, and its delta review: a partial
		// manifest this release saved proves where the ID came from, and
		// with none, only a local state does (refuseUnprovenResume).
		if err := refuseUnprovenResume(ctx, config); err != nil {
			return nil, err
		}
		return nil, p.startFresh(ctx, config)
	case err != nil:
		return nil, err
	}
	// #1435: only an upload of this source to this destination. Any
	// other one used to be finished with this source's files.
	if err := refuseOtherTarget(partialManifest, config); err != nil {
		return nil, err
	}
	// #2381 review: a pruned upload whose partial manifest was left.
	if err := refuseNamedResume(ctx, config, p.names, true); err != nil {
		return nil, err
	}
	p.resumeSource = partialManifest.SourcePath
	p.partialStored.Store(true) // #2392 review: an earlier run's
	// Create builder from existing manifest
	builder, err := manifest.NewBuilderFromExisting(partialManifest)
	if err != nil {
		return nil, fmt.Errorf("failed to create builder from existing manifest: %w", err)
	}
	// Override UploadID with the resumed upload ID
	config.UploadID = config.ResumeUploadID
	// #1959 review round 2: the deletions a resume worked out again
	// replace the interrupted run's, which the partial records.
	if config.ResumeReplanned {
		builder.SetDeletedPaths(config.DeletedPaths)
	}
	keepStoredTransferMode(config, partialManifest) // #1338
	keepStoredShardCount(config, partialManifest)   // #1439
	// #1359: with no mode recorded and nothing stored, the objects say.
	keepListedTransferMode(ctx, config.S3Client.(*s3.Client), config, config.ResumeUploadID)
	// #1318: count the stored files; a direct upload's partial manifest
	// also lists the files it scanned but hadn't stored.
	termsafe.Printf("📦 Resuming upload %s (%d files, %d chunks already uploaded)\n",
		config.ResumeUploadID, builder.StoredFileCount(), len(partialManifest.Chunks))
	return builder, nil
}

// refuseUnprovenResume refuses a resume of upload id under config's prefix
// that found no saved progress there, before it stores or deletes anything,
// when nothing of this release proves the ID came from a run of it here, and
// the upload's root wherever a release before v0.58.0 may have stored it,
// in a pre-floor tree or under another spelling of the prefix, holds an
// object, or can't be looked in, or its look fails: the look delete, scuttle
// and purge make (manifest.CheckOldLayouts). A release before v0.58.0 wrote
// an upload under whichever spelling it was given, one from v0.31.0 to
// v0.43.0 a prefix's uploads under p//uploads/, and one before v0.52.0
// stored a direct upload's files under the prefix as path.Join cleaned it,
// apart from its manifest: a direct upload to x//y kept its manifest under
// x//y/uploads/<id>/ and its files under x/y/uploads/<id>/files/. Its
// resume under x/y, on a host with no state of it, found no partial there,
// started it afresh under its ID, stored this source's files over its
// files, and its sweep deleted those its own manifest doesn't name (#3251
// review, finding 1; its delta review: the look skipped the pre-floor trees).
//
// The ID's origin decides whether the look is made (the delta review,
// finding 2: a role whose listing is scoped to the prefix, which resumed
// with v0.57.0, was refused every resume). This release writes an upload
// under the canonical prefix alone (refuseConfig) and never in a pre-floor
// tree; a local state or partial manifest a release before v0.58.0 saved is
// refused by the format floor (refusedLocalState, loadResumePartial); and a
// fresh run draws a new ID (NewPipeline, manifest.NewUploadID), or is
// refused the one a library caller gives it while that is in use, in the
// older layouts too (checkUploadIDUnused, with this look; a role that may
// not list passes it, #657). So a run holds an ID it didn't draw only past a
// look. An ID a record of this release proves, the partial manifest it saved
// at the canonical prefix (which the caller found, and this isn't called) or
// the local state it saved of this destination (stateProvesOrigin), came
// from a run of this release here, and no older release stored anything
// under it: that resume isn't looked for. The one left unproven is an
// --upload-id typed with no local state of the destination and no saved
// progress, and it is looked for, refused on what is found, a look S3
// denies, naming the grant, and one that fails. Every entry point resolves
// it so, here: `upload --resume` and `cargoship resume` resume the ID of a
// local state, a sync or ghostship cycle's included, and `create upload
// --resume` a typed or detected one.
func refuseUnprovenResume(ctx context.Context, config *PipelineConfig) error {
	client, ok := config.S3Client.(s3.ListObjectsV2APIClient)
	if !ok || client == nil || stateProvesOrigin(config) {
		return nil
	}
	_, err := manifest.CheckOldLayouts(ctx, client, config.S3Bucket, config.S3Prefix,
		config.ResumeUploadID).Judge(manifest.PreFloorDestroys, "", false)
	if err != nil {
		return fmt.Errorf("refusing to resume upload %s under %s: %w", termsafe.Line(config.ResumeUploadID),
			manifest.ShownURL(config.S3Bucket, manifest.NormalizePrefix(config.S3Prefix)), err)
	}
	return nil
}

// stateProvesOrigin reports whether the local resume state saved of the
// upload config resumes is one this release saved (resume.LoadState refuses
// an older release's) of config's bucket and prefix: a run of this release
// there drew the ID, or resumed it past refuseUnprovenResume.
func stateProvesOrigin(config *PipelineConfig) bool {
	st, err := resume.LoadState(config.ResumeUploadID)
	return err == nil && st.Bucket == config.S3Bucket && st.Prefix == config.S3Prefix
}

// loadResumePartial downloads the partial manifest of the upload config
// resumes, or returns errNoSavedProgress when there is none in S3 (#119):
// the run was interrupted before its first partial-manifest save, or the
// upload already completed. #913: an --encrypt-manifest upload's partial is
// encrypted, so it is read with the KMS client. #2364: and only one sealed
// under the upload's key is trusted. A partial manifest whose encryption
// contradicts the resume's is refused.
func loadResumePartial(ctx context.Context, config *PipelineConfig) (*manifest.Manifest, error) {
	client := config.S3Client.(*s3.Client)
	var partialManifest *manifest.Manifest
	var downloadErr error
	if config.EncryptManifest {
		kmsClient, ok := config.KMSClient.(*kms.Client)
		if !ok || kmsClient == nil || config.KMSKeyID == "" {
			return nil, fmt.Errorf("resuming an --encrypt-manifest upload needs its KMS key and client")
		}
		partialManifest, downloadErr = manifest.DownloadPartialManifestSealedUnder(ctx, client,
			kmsClient, config.S3Bucket, config.S3Prefix, config.ResumeUploadID, config.KMSKeyID)
	} else {
		partialManifest, downloadErr = manifest.DownloadPartialManifestFromS3(ctx, client, config.S3Bucket,
			config.S3Prefix, config.ResumeUploadID)
		if err := refuseSealedPartial(ctx, client, config, downloadErr); err != nil {
			return nil, err
		}
	}
	switch {
	case isNoSuchKeyErr(downloadErr):
		return nil, errNoSavedProgress
	case downloadErr != nil:
		return nil, fmt.Errorf("failed to download partial manifest for resume: %w", downloadErr)
	case partialManifest.Encryption != nil && partialManifest.Encryption.ManifestEncrypted && !config.EncryptManifest:
		// The upload was started with --encrypt-manifest; resuming it
		// without would write its manifest in plaintext.
		return nil, fmt.Errorf("upload %s was started with --encrypt-manifest; resume it with the same KMS settings "+
			"(refusing to write its manifest in plaintext)", config.ResumeUploadID)
	}
	return partialManifest, nil
}

// refuseSealedPartial refuses a resume without the KMS settings of an upload
// that has an encrypted partial manifest, downloadErr being the error of the
// download of its plaintext one. Without the KMS settings an encrypted
// partial is invisible here, and the resume would restart the upload in
// plaintext under the same ID. #2403 review item 1: and it was looked for
// only when there was no plaintext partial, so one planted beside it,
// recording no encryption, resumed the upload in plaintext.
func refuseSealedPartial(ctx context.Context, client headObjectAPI, config *PipelineConfig, downloadErr error) error {
	if downloadErr != nil && !isNoSuchKeyErr(downloadErr) {
		return nil
	}
	sealed := encryptedPartialKey(ctx, client, config.S3Bucket, config.S3Prefix, config.ResumeUploadID)
	if sealed == "" {
		return nil
	}
	// #2403 review round 2, item 2: the local state can say the upload
	// wasn't started so, and then the two disagree. Resuming with the KMS
	// settings, as this said to, was refused too.
	if stateRecordsPlaintext(config) {
		return StrayEncryptedPartial(config.ResumeUploadID, config.S3Bucket, sealed)
	}
	beside := ""
	if downloadErr == nil {
		beside = fmt.Sprintf(". Its partial manifest is encrypted, s3://%s/%s; the plaintext one "+
			"beside it (%s) is not read: nothing authenticates it, and anyone who may write to the "+
			"bucket can store one", config.S3Bucket, sealed, manifest.PartialManifestFileNameGZ)
	}
	return fmt.Errorf("upload %s was started with --encrypt-manifest%s; resume it with the same "+
		"KMS settings (refusing to write its manifest in plaintext)", config.ResumeUploadID, beside)
}

// startFresh makes a resume that found no saved progress in S3 a fresh
// upload under the resume ID (#119), under the lock openUpload took. #1359:
// an object the interrupted run's first PUT stored, which no partial
// manifest records (none is saved before something is stored), is
// overwritten by this run only in the same mode.
func (p *Pipeline) startFresh(ctx context.Context, config *PipelineConfig) error {
	if err := refuseNamedResume(ctx, config, p.names, false); err != nil { // #2381
		return err
	}
	termsafe.Printf("📦 No saved progress for %s in S3 — starting a fresh upload.\n", config.ResumeUploadID)
	config.UploadID = config.ResumeUploadID
	config.ResumeMode = false
	keepListedTransferMode(ctx, config.S3Client.(*s3.Client), config, config.ResumeUploadID)
	return nil
}
