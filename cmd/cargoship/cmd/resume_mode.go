package cmd

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// listedResumeMode judges chunkFlags, the chunk flags a resume of upload id
// under bucket and prefix was given, when nothing records how the upload
// stores its files: the objects it stored say (pipeline.ListedTransferMode).
// A direct upload refuses them, exit 2, restart naming how to start a new
// upload instead, and a listing that fails refuses them, exit 1
// (listedModeUnknownError). Otherwise it returns the mode the listing found,
// "" for neither or both, and listed true: the pipeline keeps it
// (pipeline.KeepListedTransferMode), and doesn't list again. Without chunk
// flags it lists nothing, and the pipeline lists the upload as it always has.
//
// #1856: `create upload --resume` of an upload with no local state here.
// #2022: and a resume of one whose local state records no mode, as every
// state v0.46.0 and earlier saved, and whose partial manifest records nothing
// stored, or that has none, as when the run was interrupted before its first
// partial-manifest save. Neither command listed it: listed direct, each said
// it packed every file into chunks and the pipeline resumed direct, ignoring
// the flag, and with the listing denied, each resumed into chunks and left
// the direct objects stored named by no manifest, and billed. The caller
// asks the partial manifest first (partialTransferMode).
func listedResumeMode(ctx context.Context, client s3.ListObjectsV2APIClient, bucket, prefix, id string,
	chunkFlags []string, restart string) (mode string, listed bool, err error) {
	if len(chunkFlags) == 0 {
		return "", false, nil
	}
	if mode, err = pipeline.ListedTransferMode(ctx, client, bucket, prefix, id); err != nil {
		return "", false, listedModeUnknownError(id, chunkFlags, err)
	}
	if mode == resume.TransferModeDirect {
		return "", false, directChunkFlagsErrorOr(id, chunkFlags, restart)
	}
	return mode, true, nil
}

// partialTransferMode is the transfer mode partial manifest m shows stored, as
// the pipeline keeps it (keepStoredTransferMode): chunked for a chunk, direct
// for a stored file, and "" for neither, or no partial manifest.
func partialTransferMode(m *manifest.Manifest) string {
	if m == nil {
		return ""
	}
	if len(m.Chunks) > 0 {
		return resume.TransferModeChunked
	}
	for _, e := range m.Files {
		if e.S3Key != "" {
			return resume.TransferModeDirect
		}
	}
	return ""
}

// modelessResumeMode judges chunkFlags for an `upload --resume` of upload id
// whose local state records no transfer mode (#2022), in `create upload
// --resume`'s order (createResumeFound.transferMode). A partial manifest that
// records a chunk takes the flags, and the pipeline keeps the mode it records;
// one that records a stored file refuses them, exit 2. Only when it records
// neither, or there is none, is the upload listed (listedResumeMode). #2091
// review M1: it listed whenever the state recorded no mode, so a resume of a
// chunked upload whose partial manifest records its chunks, which v0.51.1
// completed, was refused when the listing failed, saying nothing recorded how
// the upload stores its files. A partial manifest that can't be read refuses
// the flags, exit 1, as the pipeline would fail to read it. answered is
// whether the user answered yes at the prompt: a refusal then says answering
// no starts a new upload, as settleResume's do.
func modelessResumeMode(ctx context.Context, client *s3.Client, bucket, prefix, id string, chunkFlags []string,
	restart string, answered bool) (mode string, listed bool, err error) {
	mode, listed, err = func() (string, bool, error) {
		if len(chunkFlags) == 0 {
			return "", false, nil
		}
		m, err := manifest.DownloadPartialManifestFromS3(ctx, client, bucket, prefix, id)
		switch {
		case manifest.IsNotFound(err):
			m = nil
		case err != nil:
			return "", false, fmt.Errorf("read the partial manifest of upload %s to resume it: %w", id, err)
		}
		switch partialTransferMode(m) {
		case resume.TransferModeChunked:
			return "", false, nil
		case resume.TransferModeDirect:
			return "", false, directChunkFlagsErrorOr(id, chunkFlags, restart)
		}
		return listedResumeMode(ctx, client, bucket, prefix, id, chunkFlags, restart)
	}()
	if err != nil && answered {
		err = fmt.Errorf("%w. Answering no to the prompt starts a new upload instead", err)
	}
	return mode, listed, err
}

// resumeTransferMode returns the transfer mode the interrupted upload st
// recorded, which `upload --resume` keeps (#1282), after checking the upload's
// direct-mode flags against it. Re-choosing the mode switched an upload half
// way: a chunked one resumed as direct objects left its stored chunks
// referenced by no file, and a direct one packed into chunks orphaned the
// objects it had stored. A flag that asks for the other mode is a usage error.
// A state saved before the mode was recorded returns "", and the resume
// chooses as before.
func resumeTransferMode(st *resume.UploadState, directUpload, forceDirect, noDirect bool) (string, error) {
	return resumeTransferModeOr(st, directUpload, forceDirect, noDirect, "or use --force-restart to start a new upload")
}

// resumeTransferModeOr is resumeTransferMode for a command whose refusals
// name restart as the way to start a new upload instead (#1895 review round
// 2, keptOnResume).
func resumeTransferModeOr(st *resume.UploadState, directUpload, forceDirect, noDirect bool, restart string) (string, error) {
	if st == nil || st.Settings == nil {
		return "", nil
	}
	mode := st.Settings.TransferMode
	switch {
	case mode == resume.TransferModeChunked && (directUpload || forceDirect):
		return "", fmt.Errorf("%w: upload %s stores its files in chunks, and --direct-upload or --force-direct-upload "+
			"would resume it as direct objects; resume it without the flag, %s", ErrUsage, st.UploadID, restart)
	case mode == resume.TransferModeDirect && noDirect:
		return "", fmt.Errorf("%w: upload %s stores each file as its own object, and --direct-upload=false would "+
			"resume it into chunks; resume it without the flag, %s", ErrUsage, st.UploadID, restart)
	}
	return mode, nil
}

// resumeShardCount returns the shard count `upload --resume` uses for the
// interrupted upload st: the one it started with (#1439). A resume used to
// choose again, automatically or from --shard-count, and wrote its new chunks
// to shards the partial manifest doesn't have, so verify failed with "invalid
// shard ID". A --shard-count (non-zero) that disagrees is a usage error. A
// state that records no shard count returns flag; the pipeline then keeps the
// count the partial manifest records.
//
// #1887: name is the command's shard-count flag, and restart how it starts a
// new upload instead, for the refusal: upload's --shard-count and
// --force-restart, or create upload's --shards and a run without --resume.
func resumeShardCount(st *resume.UploadState, flag int, name, restart string) (int, error) {
	if st == nil || st.ShardCount <= 0 {
		return flag, nil
	}
	if flag != 0 && flag != st.ShardCount {
		return 0, fmt.Errorf("%w: upload %s stores its chunks over %d shards, and %s %d would resume it "+
			"over %d; resume it without %s, %s",
			ErrUsage, st.UploadID, st.ShardCount, name, flag, flag, name, restart)
	}
	return st.ShardCount, nil
}

// resumeChunkSize returns the fixed chunk size, in MB, a resume of the
// interrupted upload st packs the files it hasn't stored into, 0 for adaptive
// sizes (#1968): the one the upload was started with, which its state records
// (#1492), as `cargoship resume` applies it. A resume finds the chunks the
// upload stored by packing its files as the upload did, so `create upload
// --resume` and `upload --resume`, which sized them adaptively, matched none,
// and stored every file again. A state saved before v0.51.0 records create
// upload's --chunk-size-mb, which nothing applied (ChunkSizeFixed), so its
// upload was adaptive.
//
// flag is create upload's --chunk-size-mb, 0 for adaptive, and flagSet
// whether it was passed (upload has none): one that names another size exits
// 2, and restart is how the command starts a new upload instead. recorded is
// false for a state that isn't the upload's local resume state, as create
// upload's of an upload it found by its partial manifest alone, which records
// no size: flag is taken then, as before.
func resumeChunkSize(st *resume.UploadState, flag int, flagSet, recorded bool, restart string) (int, error) {
	if st == nil || !recorded {
		return flag, nil
	}
	started, was, keep := 0, "adaptive chunk sizes", ""
	switch {
	case st.ChunkSizeFixed:
		started = st.ChunkSizeMB
		was = fmt.Sprintf("--chunk-size-mb %d", started)
		keep = ", or with " + was
	case st.ChunkSizeMB > 0:
		// #1975 review: one it was started with, which wasn't applied.
		was += " (before v0.51.0, --chunk-size-mb wasn't applied)"
	}
	if flagSet && flag != started {
		return 0, fmt.Errorf("%w: upload %s was started with %s, and --chunk-size-mb is %d; resume it without "+
			"--chunk-size-mb%s, %s", ErrUsage, st.UploadID, was, flag, keep, restart)
	}
	return started, nil
}
