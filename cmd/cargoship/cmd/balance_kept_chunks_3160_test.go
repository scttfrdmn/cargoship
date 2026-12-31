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
func TestKeptNewChunks_SaysNotToDeleteThem(t *testing.T) {
	werr := errors.New("cargoship-test 3160: connection reset")
	err := keptNewChunks(werr, "b", []string{"p/shard-00/chunk-rebalance-1.tar.zst", "p/shard-01/chunk-rebalance-2.tar.zst"},
		"S3 may have got the write without answering")
	assert.ErrorIs(t, err, werr)
	assert.ErrorContains(t, err, "the 2 new chunk(s) the rebalance wrote are kept: "+
		"s3://b/p/shard-00/chunk-rebalance-1.tar.zst, s3://b/p/shard-01/chunk-rebalance-2.tar.zst")
	assert.ErrorContains(t, err, "Don't delete them: S3 may have stored this write, or may still store it, and the "+
		"manifest it stores names them")
	assert.ErrorContains(t, err, "Run balance again")
	assert.NotContains(t, err.Error(), "names none of them")
}
