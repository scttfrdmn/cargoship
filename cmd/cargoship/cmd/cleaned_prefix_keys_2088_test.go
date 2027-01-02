package cmd

import (
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// claimsUploadV is a direct upload's manifest read from x//y that records
// upload V of /src, whose files a.txt and b.txt it records at
// x/y/uploads/V/files/…, as a direct upload before #2052 stored them under the
// prefix path.Join cleaned. That is a real upload's manifest when x/y's
// uploads/V/ holds only those files, and one planted under x//y, claiming the
// ID and the files of the upload V at x/y, when its manifest is there too
// (#2088 review, H1). Since v0.58.0 FromJSON refuses such a manifest
// (#3168), and delete, prune and tag-existing no longer read its layout; it
// stays as the fixture of the frozen budget reconcile tests (#3109), built
// in memory.
func claimsUploadV() (*manifest.Manifest, []string) {
	files := []string{"x/y/uploads/V/files/a.txt", "x/y/uploads/V/files/b.txt"}
	return &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: "x//y", SourcePath: "/src",
		Files: []manifest.FileEntry{{Path: "/src/a.txt", S3Key: files[0], Size: 1}, {Path: "/src/b.txt", S3Key: files[1], Size: 1}}}, files
}
