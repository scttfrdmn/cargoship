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
func TestKeptNewChunks_SaysNotToDeleteThem(t *testing.T) {
	werr := errors.New("cargoship-test 3160: connection reset")
	newKeys := []string{"p/uploads/u-3160/shard-0/chunk-rebalance-7.tar.zst",
		"p/uploads/u-3160/shard-1/chunk-rebalance-8.tar.zst"}
	for _, tc := range []struct {
		name  string
		left  rebalanceLeft
		roots string
		left1 string // what is left if S3 stores the write
	}{
		{name: "the run vacated a chunk",
			left: rebalanceLeft{id: "u-3160", newKeys: newKeys, newBytes: 300,
				vacatedKeys: []string{"p/uploads/u-3160/shard-0/chunk-0.tar.zst"}, vacatedBytes: 1000},
			roots: "s3://b/p/uploads/u-3160/", left1: "the 1 chunk(s) this run vacated (1000 bytes)"},
		{name: "a rooted upload's vacated chunk is under /p",
			left: rebalanceLeft{id: "u-3160", newKeys: newKeys, newBytes: 300,
				vacatedKeys: []string{"/p/uploads/u-3160/shard-0/chunk-0.tar.zst",
					"/p/uploads/u-3160/shard-1/chunk-1.tar.zst"}, vacatedBytes: 2000},
			roots: "s3://b/p/uploads/u-3160/ and s3://b//p/uploads/u-3160/",
			left1: "the 2 chunk(s) this run vacated (2000 bytes)"},
		{name: "the run vacated none",
			left:  rebalanceLeft{id: "u-3160", newKeys: newKeys, newBytes: 300},
			roots: "s3://b/p/uploads/u-3160/", left1: "none, as this run vacated no chunk"},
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
			assert.ErrorContains(t, err, "Run balance again to rebalance the upload from the manifest stored then")
			for _, gone := range []string{"names none of them", "Run balance again once", "removes what", "delete them,"} {
				assert.NotContains(t, err.Error(), gone)
			}
		})
	}
}
