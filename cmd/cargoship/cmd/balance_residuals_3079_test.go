package cmd

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/s3list/s3listtest"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// tell3079 begins what a counterpart root's refusal says to tell this
// upload's leftovers from another upload's (#3079, 1).
const tell3079 = "To tell whether they are this upload's leftovers"

// remove3079 begins the commands that remove them, which follow it.
const remove3079 = "these commands remove them"

// rm3079 is the command the refusal gives that removes the object at key in
// the bucket b.
func rm3079(key string) string {
	return "\n  aws s3 rm s3://b/" + key + "\n"
}

// abort3079 is the command the refusal gives that aborts the multipart upload
// id at key in the bucket b.
func abort3079(key, id string) string {
	return "\n  aws s3api abort-multipart-upload --bucket b --key " + key + " --upload-id " + id + "\n"
}

// requireRecipe3079 fails unless msg says how to tell its possible leftovers
// from another upload's, then to leave them all unless each is confirmed,
// then gives the commands that remove them: one for each of keys and
// uploads, each by its exact key, and none for anything else (#3079, 1).
func requireRecipe3079(t *testing.T, msg string, keys []string, uploads []s3listtest.Upload) {
	t.Helper()
	tell := strings.Index(msg, tell3079)
	require.GreaterOrEqual(t, tell, 0, "it says how to tell they are leftovers")
	leave := strings.Index(msg, "leave them all")
	assert.Greater(t, leave, tell, "then to leave them all unless each is confirmed")
	remove := strings.Index(msg, remove3079)
	require.Greater(t, remove, leave, "and only then how to remove them")
	for _, k := range keys {
		assert.Contains(t, msg, headObject3010(k), "each is named, with the command that checks it")
		assert.Greater(t, strings.Index(msg, rm3079(k)), remove, "and the command that removes it: %s", k)
	}
	for _, u := range uploads {
		assert.Contains(t, msg, multipart3010(u.Key, u.UploadID))
		assert.Greater(t, strings.Index(msg, abort3079(u.Key, u.UploadID)), remove, "aborted: %s", u.Key)
	}
	assert.Equal(t, len(keys), strings.Count(msg, "\n  aws s3 rm "), "one rm a leftover, and no other")
	assert.Equal(t, len(uploads), strings.Count(msg, "abort-multipart-upload"), "one abort a leftover, and no other")
	for _, line := range strings.Split(msg, "\n") {
		if strings.Contains(line, "aws s3 rm") {
			assert.NotContains(t, line, "--recursive", "by its exact key")
			assert.NotContains(t, line, "<", "no placeholder")
		}
	}
	assert.NotContains(t, msg, "\n  ... and ", "every one is named")
	assert.NotContains(t, msg, "names the next")
}

// TestCounterpartMark_NamesEveryLeftover pins #3079, 1: a counterpart root
// whose possible leftovers a genuine upload must remove by hand named ten a
// run, and gave no command that removes one, so with thousands it took
// hundreds of runs, each key copied by hand. It names every one, says first
// how to tell they are this upload's leftovers and not another upload's,
// and only then gives, for each, the command that removes it by its exact
// key; never one for a key this upload reads there. Once they are gone the
// balance runs.
func TestCounterpartMark_NamesEveryLeftover(t *testing.T) {
	ctx := context.Background()
	m, chunk := priorKeys3010()
	src := manifest.ManifestSource{Key: "uploads/uploads/A/manifest.json.gz"}
	stored := s3listtest.Keys("uploads/uploads/A/manifest.json.gz", chunk)
	for _, tc := range []struct {
		name    string
		chunks  int
		uploads int
	}{
		{"one chunk", 1, 0},
		{"one multipart upload", 0, 1},
		{"thousands", 3000, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var keys []string
			for i := range tc.chunks {
				keys = append(keys, fmt.Sprintf("uploads/A/shard-1/chunk-rebalance-%04d.tar.zst", i))
			}
			var uploads []s3listtest.Upload
			for i := range tc.uploads {
				uploads = append(uploads, s3listtest.Upload{
					Key: fmt.Sprintf("uploads/A/shard-2/chunk-rebalance-%d.tar.zst", i), UploadID: fmt.Sprintf("mpu-%d", i)})
			}
			srv := s3listtest.NewServer(t, append(slices.Clone(stored), s3listtest.Keys(keys...)...), uploads)
			err := refuseBalanceForeign(ctx, srv.Client(), "b", "uploads", m, src)
			require.Error(t, err)
			msg := err.Error()
			if tc.chunks < 10 {
				t.Log(msg)
			}
			assert.Contains(t, msg, fmt.Sprintf("%d chunk(s) and %d multipart upload(s)", tc.chunks, tc.uploads))
			requireRecipe3079(t, msg, keys, uploads)
			requireKept3010(t, msg, chunk)
			assert.NotContains(t, msg, rm3079(chunk), "never a key this upload reads")
			assert.Contains(t, msg, "What to do: unless you confirm that each chunk and multipart upload said above")

			srv = s3listtest.NewServer(t, stored, nil)
			assert.NoError(t, refuseBalanceForeign(ctx, srv.Client(), "b", "uploads", m, src),
				"once they are gone, the balance runs")
		})
	}
}

// TestRefuseBalanceForeign_AKeyNoRunWritesInACounterpartRoot pins #3079, 2:
// an object, or a multipart upload, in the bucket root's uploads/A/, where a
// balance reads a chunk of uploads/uploads/A/ at its key before #1637, at a
// key no CargoShip run writes in an upload's root (outside shard-N/, files/
// and its manifests) refused nothing, so a balance went on beside what
// something else keeps there. It refuses outright, as for another upload's,
// erring safe: no CargoShip run wrote it, so it isn't this upload's leftover,
// and the refusal gives no command that removes it. So does one at such a
// key that the manifest reads a chunk at, which no CargoShip manifest does:
// it isn't named to keep.
func TestRefuseBalanceForeign_AKeyNoRunWritesInACounterpartRoot(t *testing.T) {
	ctx := context.Background()
	m, chunk := priorKeys3010()
	src := manifest.ManifestSource{Key: "uploads/uploads/A/manifest.json.gz"}
	stored := s3listtest.Keys("uploads/uploads/A/manifest.json.gz", chunk)
	const orphan = "uploads/A/shard-1/chunk-rebalance-7.tar.zst"
	for _, tc := range []struct {
		name    string
		objects []string
		uploads []s3listtest.Upload
		named   []string
	}{
		{name: "an object", objects: []string{"uploads/A/notes.txt"}, named: []string{headObject3010("uploads/A/notes.txt")}},
		{name: "an object under a subtree", objects: []string{"uploads/A/x/shard-0/chunk-0.tar.zst"},
			named: []string{headObject3010("uploads/A/x/shard-0/chunk-0.tar.zst")}},
		{name: "a folder marker", objects: []string{"uploads/A/"}, named: []string{headObject3010("uploads/A/")}},
		{name: "a multipart upload", uploads: []s3listtest.Upload{{Key: "uploads/A/tmp.bin", UploadID: "mpu-t"}},
			named: []string{multipart3010("uploads/A/tmp.bin", "mpu-t")}},
		{name: "a multipart upload under a subtree",
			uploads: []s3listtest.Upload{{Key: "uploads/A/x/shard-0/chunk-0.tar.zst", UploadID: "mpu-x"}},
			named:   []string{multipart3010("uploads/A/x/shard-0/chunk-0.tar.zst", "mpu-x")}},
		{name: "beside a possible leftover", objects: []string{"uploads/A/notes.txt", orphan},
			named: []string{headObject3010("uploads/A/notes.txt"), headObject3010(orphan)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := s3listtest.NewServer(t, append(slices.Clone(stored), s3listtest.Keys(tc.objects...)...), tc.uploads)
			err := refuseBalanceForeign(ctx, srv.Client(), "b", "uploads", m, src)
			require.Error(t, err, "refused")
			msg := err.Error()
			t.Log(msg)
			assert.Contains(t, msg, "refusing to balance upload A, so nothing was read or written")
			at := 0
			for _, n := range tc.named {
				i := strings.Index(msg, n)
				require.GreaterOrEqual(t, i, 0, "named, with the command that checks it: %q", n)
				assert.Greater(t, i, at, "in order, what refuses it first: %q", n)
				at = i
			}
			assert.Contains(t, msg, "at keys no CargoShip run writes in an upload's root")
			assert.Contains(t, msg, "Leave all of it where it is")
			assert.NotContains(t, msg, "leftover")
			assert.NotContains(t, msg, "unless")
			assert.Contains(t, msg, "What to do: don't balance this upload")
			requireNoRemoval3010(t, msg)
			requireKept3010(t, msg, chunk)
		})
	}

	// Only a key shaped as a chunk's relative key has a key before #1637
	// (manifest.ObjectKeys), so a balance reads none of these at such a key;
	// the mark is told it does, as TestCounterpartMark_ListsShareNoKey tells
	// it of a file and a manifest.
	t.Run("one the manifest reads a chunk at", func(t *testing.T) {
		const root = "uploads/A/"
		for _, odd := range []string{root + "notes.txt", root + "x/shard-0/chunk-0.tar.zst"} {
			for _, upload := range []bool{false, true} {
				objects, uploads := []string{odd}, []s3listtest.Upload(nil)
				if upload {
					objects, uploads = nil, []s3listtest.Upload{{Key: odd, UploadID: "mpu-r"}}
				}
				srv := s3listtest.NewServer(t, s3listtest.Keys(objects...), uploads)
				r := newChunkReadCheck(srv.Client(), "b", "uploads", m, src)
				r.readable[odd] = true
				require.NoError(t, r.list(ctx, []string{root}))
				require.NoError(t, r.mark(ctx, []string{root}))
				c := r.marks[root]
				require.NotNil(t, c, "refused: %s, a multipart upload %v", odd, upload)
				assert.True(t, c.another(), "outright: %s, a multipart upload %v", odd, upload)
				assert.NotContains(t, c.reads, odd, "not named to keep")
			}
		}
	})
}
