package cmd

import (
	"context"
	"slices"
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

// TestJudgeOutside_FindsAManifestUnderThePrefixAsTyped pins finding 6 of the
// #2663 review, round 4. A direct upload before v0.52.0 to x//y stored its
// files under x/y/uploads/<id>/ and its manifest under x//y/uploads/<id>/.
// With --allow-outside-objects, delete looked for that upload's manifest in
// the roots of the file's key alone, found none, and took the file of a
// live upload. The emulator stores x//y and x/y as one path, so this is
// judged against a bucket of keys. The #2781 review, round 1: a file in an
// upload root that holds no manifest isn't taken either, flag or not, and
// refuses nothing: it is kept, with its root, and listed, as that root may
// be another dataset's.
func TestJudgeOutside_FindsAManifestUnderThePrefixAsTyped(t *testing.T) {
	const (
		prefix = "x//y"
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
		{"its manifest under the prefix as typed", []string{"x//y/uploads/" + other + "/manifest.json.gz", file}, true},
		{"its manifest there before #1012", []string{"x//y//uploads/" + other + "/manifest.json", file}, true},
		{"its manifest in the root the file is in", []string{"x/y/uploads/" + other + "/manifest.json.gz", file}, true},
		{"no manifest", []string{file}, false},
		{"only the backup a prune keeps", []string{"x//y/uploads/" + other + "/manifest.json.gz" + preCompactBackupSuffix, file}, false},
		{"another upload's manifest", []string{"x//y/uploads/" + own + "/manifest.json.gz", file}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := outsideLister2663{fakeLister2298: newFakeLister2298(c.stored...)}
			j, err := judgeOutside(context.Background(), f, "b", prefix, own, nil, cont, true)
			require.NoError(t, err)
			assert.Empty(t, j.taken, "a file in another upload root is never taken")
			if c.live {
				assert.Equal(t, [][]string{{file}}, j.kept)
				assert.Empty(t, j.rooted)
			} else {
				assert.Empty(t, j.kept)
				assert.Equal(t, map[string]string{file: "x/y/uploads/" + other + "/"}, j.rooted, "kept, with its root")
			}
			j, err = judgeOutside(context.Background(), f, "b", prefix, own, nil, cont, false)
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
// #2663 review, round 4: a chunk's prior key is placed by the prefix and
// bucket its manifest records, so a planted one names any object of the
// bucket shaped like a chunk balance made, as the chunk of a version of
// dataset q that prune compacted, whose root holds no manifest. Each key is
// derived when it is outside the roots its object is placed in.
func TestContainedKeys_PlacesEachKeyByItsOwnLocation(t *testing.T) {
	const id = "20261221-2222cccc2222cccc"
	rel := "uploads/" + id + "/shard-0/chunk-rebalance-0.tar.zst"
	for _, c := range []struct {
		name, recorded, bucket, read string
		derived                      []string
	}{
		{"a bucket named uploads", "p", "uploads", "p", []string{"p/" + id + "/shard-0/chunk-rebalance-0.tar.zst"}},
		{"a pruned version of another dataset", "uploads", "", "q/uploads", []string{"q/uploads/" + id + "/shard-0/chunk-rebalance-0.tar.zst"}},
		{"the bucket root's upload of the ID", "uploads", "", "uploads", []string{"uploads/" + id + "/shard-0/chunk-rebalance-0.tar.zst"}},
		{"no prior key", "p", "", "p", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := &manifest.Manifest{Version: "2.3", UploadID: id, Prefix: c.recorded, Bucket: c.bucket,
				Chunks: []manifest.ChunkEntry{{S3Key: rel}}}
			cont := containedKeys(m, c.read, id, nil)
			var derived []string
			for k := range cont.derived {
				derived = append(derived, k)
			}
			assert.ElementsMatch(t, c.derived, derived)
			assert.Subset(t, cont.own, derived, "taken with the object, once judged")
			assert.Empty(t, cont.merged)
			assert.Empty(t, cont.outside)

			err := cont.derivedRefusal("b", id, cont.own, false)
			if len(c.derived) == 0 {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.ErrorContains(t, err, "refusing to delete upload "+id+", so nothing was deleted, its manifest neither")
			assert.ErrorContains(t, err, "- s3://b/"+c.derived[0])
			assert.ErrorContains(t, err, "--allow-outside-objects deletes them with the upload")
			assert.NoError(t, cont.derivedRefusal("b", id, cont.own, true), "with consent")
			assert.NoError(t, cont.derivedRefusal("b", id, slices.DeleteFunc(slices.Clone(cont.own),
				func(k string) bool { return cont.derived[k] }), false), "nor when it isn't stored, or is kept")
		})
	}
}
