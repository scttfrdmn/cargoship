package cmd

import (
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// refuseRootedPrefix refuses a resume of state's upload when its prefix is a
// pipeline.StrayPrefix (#2132): one that starts with "/" or ends in "//",
// which keys the upload's objects where no reader looked for them, and,
// since #2139, where delete and the listers still don't for "/x". A release
// before v0.44.0 saved "/x" for `s3://b//x` and "x//" for `s3://b/x///`, and
// create upload before v0.45.0 saved its --prefix as typed. A resume stored
// the chunks under the prefix as saved, but the manifest under the
// normalized one, and reported the upload complete, though no release
// before v0.52.0 could restore it. The refusal comes before the resume
// writes anything, the state included.
func refuseRootedPrefix(state *resume.UploadState) error {
	recorded := &manifest.Manifest{UploadID: state.UploadID, SourcePath: state.SourceDir, Bucket: state.Bucket, Prefix: state.Prefix}
	return pipeline.RefuseStrayPrefix(recorded, state.Bucket, "its local resume state")
}
