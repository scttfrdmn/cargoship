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
		"No new version was written (#2151)",
		"upload without --incremental",
	} {
		assert.Contains(t, msg, want)
	}
	assert.NotContains(t, msg, "/src/d.txt", "it names three")
}

// TestRefuseMisreadChain_RefusesWhatTheCheckFinds pins the refusal from what
// manifest.BuiltOnMisreads returns (#2151 review, L2), on a chain whose
// merged view reads an object by a wrong prefix: V2, at y, records its
// a.txt at the key V1, written under x, records its b.txt at, which no
// writer does, and the merged view reads the key by x. A chain a writer
// stores isn't read so with the fix in, so sync's, `upload --incremental`'s
// and resume's calls are reached only from such a chain.
func TestRefuseMisreadChain_RefusesWhatTheCheckFinds(t *testing.T) {
	const v1, v2 = "20261209-0000000000000001", "20261209-0000000000000002"
	key := manifest.UploadKey("x", v1, "files/b.txt")
	chain := []*manifest.Manifest{
		{Version: manifest.ManifestVersion, UploadID: v2, Bucket: "b", Prefix: "y", SourcePath: "/src", PreviousManifestID: v1,
			SyncType: manifest.SyncTypeIncremental, Files: []manifest.FileEntry{{Path: "/src/a.txt", S3Key: key, Size: 1}}},
		{Version: manifest.ManifestVersion, UploadID: v1, Bucket: "b", Prefix: "x", SourcePath: "/src",
			Files: []manifest.FileEntry{{Path: "/src/b.txt", S3Key: key, Size: 1}}},
	}
	err := refuseMisreadChain("b", "y", chain, "run `cargoship sync --force`")
	var mis *misreadChainError
	require.True(t, errors.As(err, &mis), "refused: %v", err)
	assert.Equal(t, "a version written under s3://b/y on this chain would read 1 of the objects its versions store at "+
		`other keys than they do, so it wouldn't restore them: "/src/a.txt" of upload `+v2+", stored at s3://b/y/x/uploads/"+
		v1+"/files/b.txt, would be read at s3://b/y/uploads/"+v1+"/files/b.txt. No new version was written (#2151). "+
		"This is a bug in this build; report it, and run `cargoship sync --force`", err.Error())
}
