//go:build integration

package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestVerify_StorageCheckFindsAChunkAtItsPriorKey pins #1665: plain verify
// checks how the manifest is stored against the data it names, sampled at
// the chunk's key and its pre-#1012 twin only. A chunk an earlier balance
// stored at its PriorObjectKey (#1637), which restore and verify --deep
// read, was "not there", so verify said "Manifest storage: not checked".
func TestVerify_StorageCheckFindsAChunkAtItsPriorKey(t *testing.T) {
	e := newUploadEmulator(t)
	m, url := e.upload1637(t, files1637, "--direct-upload=false")
	require.Len(t, m.Chunks, 1, "the test needs every chunk at its prior key")
	at := e.rebalanced1637(t, m)
	require.Contains(t, e.keys(t, prior1637), at)

	out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion)
	require.NoError(t, err, out)
	assert.NotContains(t, out, "Manifest storage: not checked", "the storage check must find the chunk where a read does")

	out, err = runOut(t, NewVerifyCmd(), url, "--region", testRegion, "--deep")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Deep verification PASS")
}
