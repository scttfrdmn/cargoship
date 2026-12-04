//go:build integration

package cmd

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestEstimate_ObjectsAreWhatUploadStores pins #1529 against the emulator:
// estimate prices the objects upload stores, the chunks of a chunked tree and
// the files of one it stores direct. It priced every tree as one archive.
func TestEstimate_ObjectsAreWhatUploadStores(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	for _, tc := range []struct {
		name   string
		files  int
		direct bool
	}{
		{"chunked", 2500, false},
		{"direct", 10, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := tinyFilesTree(t, tc.files)
			prefix := fmt.Sprintf("estimate-1529-%s-%d", tc.name, time.Now().UnixNano())
			out, err := e.upload(t, src, prefix)
			require.NoError(t, err, out)
			ms := e.manifestsUnder(t, prefix)
			require.Len(t, ms, 1)
			stored := ms[0].TotalChunks
			if tc.direct {
				require.Zero(t, stored, "a small tree is stored direct")
				stored = len(ms[0].Files)
			}
			require.Positive(t, stored)

			archives, _ := estimateHeadline(t, src) // after the upload: it points AWS at a fake endpoint
			assert.Equal(t, stored, archives, "estimate's objects are the ones upload stored")
		})
	}
}
