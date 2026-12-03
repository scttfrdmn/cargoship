package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRetargetWarning covers the wording of #1359's warning for each way a
// source path can resolve elsewhere than at its previous sync. The emulator
// tests run the link-to-link cases end to end.
func TestRetargetWarning(t *testing.T) {
	via42 := &manifest.Manifest{UploadID: "u-42", SourcePath: "/data/run-42", SourceLink: "/data/latest"}
	dirLatest := &manifest.Manifest{UploadID: "u-dir", SourcePath: "/data/latest"}
	prev43 := &manifest.Manifest{UploadID: "u-43"}

	for _, tc := range []struct {
		name     string
		root     manifest.SourceRoot
		viaGiven *manifest.Manifest
		prev     *manifest.Manifest
		want     string
	}{
		{"the link moved to a directory with no dataset", manifest.SourceRoot{Given: "/data/latest", Resolved: "/data/run-43"},
			via42, nil,
			"/data/latest now points at /data/run-43, but the previous sync of it (upload u-42) followed it to /data/run-42. " +
				"A dataset belongs to the directory, not to the link, so this sync starts a new dataset for /data/run-43 " +
				"and uploads it in full; the dataset of /data/run-42 is left as it is"},
		{"the link moved to a directory with a dataset", manifest.SourceRoot{Given: "/data/latest", Resolved: "/data/run-43"},
			via42, prev43,
			"/data/latest now points at /data/run-43, but the previous sync of it (upload u-42) followed it to /data/run-42. " +
				"A dataset belongs to the directory, not to the link, so this sync attaches to dataset ds-43, the dataset of " +
				"/data/run-43 (its newest version is upload u-43, version 3); the dataset of /data/run-42 is left as it is"},
		{"the link is a directory now", manifest.SourceRoot{Given: "/data/latest", Resolved: "/data/latest"},
			via42, nil,
			"/data/latest is now a directory, not a symbolic link, but the previous sync of it (upload u-42) followed it to " +
				"/data/run-42. A dataset belongs to the directory, not to the link, so this sync starts a new dataset for " +
				"/data/latest and uploads it in full; the dataset of /data/run-42 is left as it is"},
		{"the directory is a link now", manifest.SourceRoot{Given: "/data/latest", Resolved: "/data/run-43"},
			dirLatest, nil,
			"/data/latest now points at /data/run-43, but the previous sync of it (upload u-dir) backed up the directory " +
				"that was there. A dataset belongs to the directory, not to the link, so this sync starts a new dataset for " +
				"/data/run-43 and uploads it in full; the dataset of /data/latest is left as it is"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, retargetWarning(tc.root, tc.viaGiven, tc.prev, "ds-43", 3))
		})
	}
}
