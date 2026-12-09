package cmd

import (
	"fmt"
	"strings"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// refuseRootedPrefix refuses a resume of state's upload when its prefix
// starts with "/" (#2132). A release before v0.44.0 (#1012) kept the slash
// after the bucket in `s3://b//x`, so the upload's state recorded the prefix
// "/x", and the upload stored its objects under /x/uploads/<id>/. A resume
// stored the rest of its chunks there, the prefix as saved, but its manifest
// under the normalized x/uploads/<id>/, and reported the upload complete,
// though it couldn't be restored. The refusal comes before the resume writes
// anything, the state included, and says where the upload is stored and how
// to start it again.
func refuseRootedPrefix(state *resume.UploadState) error {
	if !strings.HasPrefix(state.Prefix, "/") {
		return nil
	}
	dest := "s3://" + state.Bucket
	if p := manifest.NormalizePrefix(state.Prefix); p != "" {
		dest += "/" + p
	}
	return fmt.Errorf("upload %s was started by a release before v0.44.0 at s3://%s/%s, which kept the slash after the "+
		"bucket, so what it stored is under the key prefix %s/uploads/%s/ in bucket %s (#2132). This release would store "+
		"its manifest under %s%s/ instead, so a resume would leave the upload's chunks and its manifest under different "+
		"prefixes, and it couldn't be restored. Nothing was written, and its local resume state is kept. Start the "+
		"upload again with `cargoship upload %s %s`, then remove this state with `cargoship resume clean %s`. The objects "+
		"the stopped run stored under %s/uploads/%s/ are left, and billed, until you remove them",
		state.UploadID, state.Bucket, state.Prefix, state.Prefix, state.UploadID, state.Bucket,
		manifest.UploadsPrefix(state.Prefix), state.UploadID, shellWord(state.SourceDir), dest, state.UploadID,
		state.Prefix, state.UploadID)
}
