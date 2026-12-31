package cmd

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestKeptNewChunks_SaysNotToDeleteThem pins #3160 in unit: a balance that
// keeps its new chunks, since its manifest write may yet be stored, said to
// delete them if the upload's manifest named none of them, and a manifest S3
// stored after that named what the delete removed. It names each chunk, says
// not to delete them, and to run balance again.
//
// The #3177 review, round 2: and what it leaves that no manifest names
// either way, with the count and bytes of each, under the root the keys are
// at: a rooted upload's chunks it vacated are under /p/uploads/<id>/
// (finding 7). Round 1's promise that the next balance removes them is gone.
//
// Round 3, 1: a balance again is safe only once this write can't replace
// what that balance stores. A conditional write can't: S3 refuses it once
// another manifest is stored. A plain one, as a store that gave no ETag for
// the manifest read makes, can land after a balance again stored its
// manifest and deleted the chunks it vacated, and names those chunks; so
// the error says to wait until it can't land. Round 3, 2: what it vacated
// is said as what the delete after a stored manifest would remove: no chunk
// another upload names, nor one it may own, which round 2 said was named by
// none, and billed.
func TestKeptNewChunks_SaysNotToDeleteThem(t *testing.T) {
	werr := errors.New("cargoship-test 3160: connection reset")
	newKeys := []string{"p/uploads/u-3160/shard-0/chunk-rebalance-7.tar.zst",
		"p/uploads/u-3160/shard-1/chunk-rebalance-8.tar.zst"}
	const manifestKey = "p/uploads/u-3160/manifest.json.gz"
	vacated := []string{"p/uploads/u-3160/shard-0/chunk-0.tar.zst"}
	conditional := "Run balance again to rebalance the upload from the manifest stored then: this write was " +
		"conditional on the manifest this run read, so S3 can't store it over the one a balance again stores"
	plain := "This write was a plain one, as S3 gave no ETag for the manifest this run read, so it may still " +
		"land and replace the manifest a balance again stores, which then names chunks that balance deleted. Run " +
		"balance again once nothing under s3://b/p/uploads/u-3160/ has been written for 15 minutes, when the " +
		"write has landed or never will: it rebalances the upload from the manifest stored then"
	for _, tc := range []struct {
		name  string
		left  rebalanceLeft
		roots string
		left1 string // what is left if S3 stores the write
		again string // the way on
	}{
		{name: "the run vacated a chunk",
			left: rebalanceLeft{id: "u-3160", newKeys: newKeys, newBytes: 300, obsolete: vacated,
				vacatedKeys: vacated, vacatedBytes: 1000, conditional: true, manifestKey: manifestKey},
			roots: "s3://b/p/uploads/u-3160/",
			left1: "the 1 chunk(s) this run vacated that no other upload names (1000 bytes)", again: conditional},
		{name: "a rooted upload's vacated chunk is under /p",
			left: rebalanceLeft{id: "u-3160", newKeys: newKeys, newBytes: 300,
				vacatedKeys: []string{"/p/uploads/u-3160/shard-0/chunk-0.tar.zst",
					"/p/uploads/u-3160/shard-1/chunk-1.tar.zst"}, vacatedBytes: 2000, conditional: true,
				manifestKey: manifestKey},
			roots: "s3://b/p/uploads/u-3160/ and s3://b//p/uploads/u-3160/",
			left1: "the 2 chunk(s) this run vacated that no other upload names (2000 bytes)", again: conditional},
		{name: "the run vacated none",
			left: rebalanceLeft{id: "u-3160", newKeys: newKeys, newBytes: 300, conditional: true,
				manifestKey: manifestKey},
			roots: "s3://b/p/uploads/u-3160/", left1: "none, as this run vacated no chunk", again: conditional},
		{name: "another upload names each chunk the run vacated",
			left: rebalanceLeft{id: "u-3160", newKeys: newKeys, newBytes: 300, obsolete: vacated, conditional: true,
				manifestKey: manifestKey},
			roots: "s3://b/p/uploads/u-3160/",
			left1: "none: another upload names, or may own, each chunk this run vacated", again: conditional},
		{name: "what the run vacated can't be told",
			left: rebalanceLeft{id: "u-3160", newKeys: newKeys, newBytes: 300, obsolete: vacated, conditional: true,
				manifestKey: manifestKey, vacatedErr: errors.New("cargoship-test 3177: throttled")},
			roots: "s3://b/p/uploads/u-3160/",
			left1: "the chunks this run vacated that no other upload names, which this run can't tell: " +
				"cargoship-test 3177: throttled", again: conditional},
		{name: "a plain write",
			left: rebalanceLeft{id: "u-3160", newKeys: newKeys, newBytes: 300, obsolete: vacated,
				vacatedKeys: vacated, vacatedBytes: 1000, manifestKey: manifestKey},
			roots: "s3://b/p/uploads/u-3160/",
			left1: "the 1 chunk(s) this run vacated that no other upload names (1000 bytes)", again: plain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := keptNewChunks(werr, "b", tc.left, "S3 may have got the write without answering")
			assert.ErrorIs(t, err, werr)
			assert.ErrorContains(t, err, "the 2 new chunk(s) the rebalance wrote are kept: "+
				"s3://b/p/uploads/u-3160/shard-0/chunk-rebalance-7.tar.zst, "+
				"s3://b/p/uploads/u-3160/shard-1/chunk-rebalance-8.tar.zst")
			assert.ErrorContains(t, err, "Don't delete them: S3 may have stored this write, or may still store it, "+
				"and the manifest it stores names them")
			assert.ErrorContains(t, err, "This balance deletes nothing, so what it leaves under "+tc.roots+" that no "+
				"manifest names, billed, depends on the write: if S3 stores it, "+tc.left1+"; if it doesn't, the 2 "+
				"new chunk(s) it wrote (300 bytes)")
			assert.ErrorContains(t, err, tc.again)
			gone := []string{"names none of them", "removes what", "delete them,", "this run vacated ("}
			if tc.again == conditional {
				gone = append(gone, "Run balance again once")
			} else {
				gone = append(gone, conditional)
			}
			for _, gone := range gone {
				assert.NotContains(t, err.Error(), gone)
			}
		})
	}
}
