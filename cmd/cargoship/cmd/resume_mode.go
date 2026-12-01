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
	if st == nil || st.Settings == nil {
		return "", nil
	}
	mode := st.Settings.TransferMode
	switch {
	case mode == resume.TransferModeChunked && (directUpload || forceDirect):
		return "", fmt.Errorf("%w: upload %s stores its files in chunks, and --direct-upload or --force-direct-upload "+
			"would resume it as direct objects; resume it without the flag, or use --force-restart to start a new upload",
			ErrUsage, st.UploadID)
	case mode == resume.TransferModeDirect && noDirect:
		return "", fmt.Errorf("%w: upload %s stores each file as its own object, and --direct-upload=false would "+
			"resume it into chunks; resume it without the flag, or use --force-restart to start a new upload",
			ErrUsage, st.UploadID)
	}
	return mode, nil
}
