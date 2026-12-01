//go:build integration

package cmd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestVerifyDeep_FramedChunkWithoutChecksumsIsNotOK pins #1334: verify --deep
// reported a framed chunk whose frames record no checksums as OK ("✓ chunk 0")
// after checking only the frame layout and the zstd frame headers, so the
// chunk line claimed a digest check that never happened. The chunk is now
// reported as structure checked, with no checksum to compare. The overall
// result is unchanged: it passes when every file has its own checksum, and
// fails when the files rely on the chunk's.
func TestVerifyDeep_FramedChunkWithoutChecksumsIsNotOK(t *testing.T) {
	e := newUploadEmulator(t)
	for _, tc := range []struct {
		name          string
		keepFileSums  bool
		wantPass      bool
		wantFinalLine string
	}{
		{"files keep their checksums", true, true, "Deep verification PASS"},
		{"files rely on the chunk", false, false, "Deep verification FAIL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := "nosums-pass"
			if !tc.keepFileSums {
				prefix = "nosums-fail"
			}
			m, url := e.uploadChunked(t, prefix)
			require.Len(t, m.Chunks, 1)
			require.NotEmpty(t, m.Chunks[0].Frames, "the test needs a framed chunk")
			require.Empty(t, m.Chunks[0].Checksum, "a framed chunk records no whole-object checksum (#522)")
			for i := range m.Chunks[0].Frames {
				m.Chunks[0].Frames[i].Checksum = ""
			}
			if !tc.keepFileSums {
				for i := range m.Files {
					m.Files[i].Checksum = ""
				}
			}
			require.NoError(t, m.UploadToS3(context.Background(), e.s3, true))

			out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion, "--deep", "--verbose")
			if tc.wantPass {
				require.NoError(t, err, out)
			} else {
				require.Error(t, err, out)
				assert.Equal(t, ExitError, ExitCode(err))
			}
			assert.NotContains(t, out, "✓ chunk 0", "the chunk line must not say OK")
			assert.Contains(t, out, "⚠ chunk 0 STRUCTURE ONLY: ")
			assert.Contains(t, out, "structure checked, no checksum to compare")
			assert.Contains(t, out, "📊 Deep Verify: 0 OK, 0 corrupted, 0 missing, 0 unverifiable, 1 structure checked only (of 1 chunks)")
			assert.NotContains(t, out, "all 1 chunk objects match the manifest")
			assert.Contains(t, out, tc.wantFinalLine)
		})
	}
}
