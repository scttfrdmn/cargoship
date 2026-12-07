package cmd

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestPrintSlashed (#1886 review round 2): a restore says on stderr which
// file it took a target for that no file is named as written, found with
// its `\` read as separators, and says nothing otherwise.
func TestPrintSlashed(t *testing.T) {
	var w bytes.Buffer
	printSlashed(&w, &manifest.RestoreStats{})
	assert.Empty(t, w.String())

	printSlashed(&w, &manifest.RestoreStats{Slashed: []string{`sub\y.txt as /home/u/data/sub/y.txt`}})
	assert.Equal(t, "⚠️  Restored sub\\y.txt as /home/u/data/sub/y.txt: no file is named so as written, so its \\ "+
		"was read as a separator\n", w.String())
}
