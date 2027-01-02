package cmd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// outsideLister2663 is a bucket of keys for judgeOutside, which makes only
// LISTs of objects on the paths these tests take.
type outsideLister2663 struct {
	*fakeLister2298
	s3MultipartAPI
}

// TestJudgeOutside_FindsTheManifestInTheFilesRoot pins finding 6 of the
// #2663 review, round 4: with --allow-outside-objects, delete never takes
// the file of another upload whose manifest is in the root the file is in.
// The #2781 review, round 1: a file in an upload root that holds no
// manifest isn't taken either, flag or not, and refuses nothing: it is
// kept, with its root, and listed, as that root may be another dataset's.
// The manifest of a direct upload before v0.52.0 to x//y, under
// x//y/uploads/<id>/, is one no release since v0.58.0 reads (#3168).
func TestJudgeOutside_FindsTheManifestInTheFilesRoot(t *testing.T) {
	const (
		prefix = "x/y"
		own    = "20261221-0000aaaa0000aaaa"
		other  = "20261221-1111bbbb1111bbbb"
	)
	file := "x/y/uploads/" + other + "/files/a.txt"
	cont := containment{outside: [][]string{{file}}}
	for _, c := range []struct {
		name   string
		stored []string
		live   bool
	}{
		{"its manifest in the root the file is in", []string{"x/y/uploads/" + other + "/manifest.json.gz", file}, true},
		{"no manifest", []string{file}, false},
		{"only the backup a prune keeps", []string{"x/y/uploads/" + other + "/manifest.json.gz" + preCompactBackupSuffix, file}, false},
		{"another upload's manifest", []string{"x/y/uploads/" + own + "/manifest.json.gz", file}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := outsideLister2663{fakeLister2298: newFakeLister2298(c.stored...)}
			j, err := judgeOutside(context.Background(), f, "b", prefix, own, cont, true)
			require.NoError(t, err)
			assert.Empty(t, j.taken, "a file in another upload root is never taken")
			if c.live {
				assert.Equal(t, [][]string{{file}}, j.kept)
				assert.Empty(t, j.rooted)
			} else {
				assert.Empty(t, j.kept)
				assert.Equal(t, map[string]string{file: "x/y/uploads/" + other + "/"}, j.rooted, "kept, with its root")
			}
			j, err = judgeOutside(context.Background(), f, "b", prefix, own, cont, false)
			require.NoError(t, err)
			assert.Empty(t, j.taken, "and without consent, nothing outside")
			if c.live {
				assert.Error(t, j.refusal("b", own))
			} else {
				assert.NoError(t, j.refusal("b", own), "one kept refuses nothing")
				assert.Equal(t, map[string]string{file: "x/y/uploads/" + other + "/"}, j.rooted)
			}
		})
	}
}

// TestContainedKeys_PlacesEachKeyByItsOwnLocation pins finding 5 of the
// #2663 review, round 4, as v0.58.0 reads it (#3168): a chunk's prior key
// was placed by the prefix and bucket its manifest records, so a planted one
// named any object of the bucket shaped like a chunk balance made. A
// balanced chunk has its one key now, in the upload's own root, whatever
// bucket the manifest records, and nothing else is taken with it.
func TestContainedKeys_PlacesEachKeyByItsOwnLocation(t *testing.T) {
	const id = "20261221-2222cccc2222cccc"
	rel := "uploads/" + id + "/shard-0/chunk-rebalance-0.tar.zst"
	for _, c := range []struct {
		name, recorded, bucket, read string
	}{
		{"a bucket named uploads", "p", "uploads", "p"},
		{"a pruned version of another dataset", "uploads", "", "q/uploads"},
		{"the bucket root's upload of the ID", "uploads", "", "uploads"},
		{"a prefix", "p", "", "p"},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := &manifest.Manifest{Version: "2.3", UploadID: id, Prefix: c.recorded, Bucket: c.bucket,
				Chunks: []manifest.ChunkEntry{{S3Key: rel}}}
			cont := containedKeys(m, c.read, id)
			assert.Equal(t, []string{manifest.UploadsPrefix(c.read) + id + "/shard-0/chunk-rebalance-0.tar.zst"}, cont.own)
			assert.Empty(t, cont.merged)
			assert.Empty(t, cont.outside)
		})
	}
}
