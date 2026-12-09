package cmd

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRefuseMisreadChain pins the refusal sync and incremental upload make
// of a chain a new version's readers would read elsewhere than its versions
// do (#2151), and that a chain copied to the prefix it is read from, which
// they read alike, isn't refused.
func TestRefuseMisreadChain(t *testing.T) {
	const v1 = "20261209-0000000000000001"
	v := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: v1, Bucket: "b", Prefix: "x", SourcePath: "/src",
		Files: []manifest.FileEntry{{Path: "/src/old.txt", S3Key: manifest.UploadKey("x", v1, "files/old.txt"), Size: 1}}}
	assert.NoError(t, refuseMisreadChain("b", "y", []*manifest.Manifest{v}, "upload without --incremental"),
		"a copy at y reads alike on its own and through the new version")
	assert.NoError(t, refuseMisreadChain("b", "x", []*manifest.Manifest{v}, "upload without --incremental"))

	err := error(&misreadChainError{bucket: "b", prefix: "y", full: "upload without --incremental", misreads: []manifest.BuiltOnMisread{
		{UploadID: v1, Path: "/src/a.txt", Key: "y/uploads/" + v1 + "/files/a.txt", ReadAt: "y/x/uploads/" + v1 + "/files/a.txt"},
		{UploadID: v1, Path: "/src/b.txt", Key: "y/b", ReadAt: "y/x/b"},
		{UploadID: v1, Key: "y/c", ReadAt: "y/x/c"},
		{UploadID: v1, Path: "/src/d.txt", Key: "y/d", ReadAt: "y/x/d"},
	}})
	var mis *misreadChainError
	require.True(t, errors.As(err, &mis))
	msg := err.Error()
	for _, want := range []string{
		"s3://b/y on this chain would read 4 of the objects",
		`"/src/a.txt" of upload ` + v1 + ", stored at s3://b/y/uploads/" + v1 + "/files/a.txt, would be read at s3://b/y/x/uploads/" + v1 + "/files/a.txt",
		"a chunk of upload " + v1,
		", and 1 more",
		"Nothing was written (#2151)",
		"upload without --incremental",
	} {
		assert.Contains(t, msg, want)
	}
	assert.NotContains(t, msg, "/src/d.txt", "it names three")
}
