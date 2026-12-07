package cmd

import (
	"fmt"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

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
