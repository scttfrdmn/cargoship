package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestLegacyChunksError_SaysARestoreReadsTheChunks pins #1757's round-1
// review, N9: the full version a chain with pre-#1012 "//" chunks gets said
// a restore can't reach them. A restore reads them there since #1113.
func TestLegacyChunksError_SaysARestoreReadsTheChunks(t *testing.T) {
	msg := (&legacyChunksError{uploadID: "20200101-legacy01", prefix: "p/"}).Error()
	t.Log(msg)
	assert.NotContains(t, msg, "can't reach")
	assert.Contains(t, msg, "a restore reads them")
	assert.Contains(t, msg, "full version")
}
