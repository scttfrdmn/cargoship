//go:build integration

package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRunOneSync_TheUploadReadsTheRootItOpened is #2273's check of a
// cycle's upload: its pipeline scanned the watch path again, by its path,
// after the cycle's last check (#2206), so a link put in place just after
// that check had the upload store the tree it pointed to, under the watch
// path's name: the files outside it, and their bytes. The pipeline now reads
// through the handle the cycle opened as it started, so the version holds
// the watch path's files, and no others.
func TestRunOneSync_TheUploadReadsTheRootItOpened(t *testing.T) {
	for _, tc := range swaps2273 {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			base, docs := handleTree2273(t)
			sw := newLinkSwap2273(t, base, tc.rel, tc.other)
			t.Cleanup(sw.undo)
			p := fleetCycleParams(t, e, docs, e.s3)
			p.force = true
			p = heldCycle(t, p, docs, func(stage string, check func(string) error) error {
				err := check(stage)
				if err == nil && stage == rootBeforeUpload {
					sw.swap() // just after the last check
				}
				return err
			})
			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			require.NotNil(t, res.Result)
			require.True(t, res.Result.Success, "errors: %v", res.Result.Errors)
			if sw.refusals > 0 {
				t.Skip("the OS refused the swap, so the upload had nothing to resist")
			}

			m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, res.Result.UploadID)
			require.NoError(t, err)
			sum := sha256.Sum256([]byte(mine2273))
			got := map[string]string{}
			for _, f := range m.Files {
				got[path.Base(f.Path)] = f.Checksum
				assert.Equal(t, int64(len(mine2273)), f.Size, "%s: the watch path's file, by its size", f.Path)
			}
			assert.Equal(t, map[string]string{"mine.txt": hex.EncodeToString(sum[:])}, got,
				"the version holds the watch path's file, by its bytes, and none from outside it")
		})
	}
}
