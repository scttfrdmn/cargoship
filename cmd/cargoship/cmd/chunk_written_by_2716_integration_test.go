//go:build integration

package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	versionpkg "github.com/scttfrdmn/cargoship/internal/version"
)

// TestUpload_AChunkRecordsTheReleaseThatWroteIt pins the #2716 review's
// second round through a real upload: each chunk it writes records the
// release that wrote it (written_by), so a restore and a verify --deep of
// it bound the chunk's decode (#2701). A chunk an earlier release wrote
// records none, and isn't bounded.
func TestUpload_AChunkRecordsTheReleaseThatWroteIt(t *testing.T) {
	e := newUploadEmulator(t)
	m, url := e.uploadChunked(t, "written-by-2716")
	require.NotEmpty(t, m.Chunks)
	for _, c := range m.Chunks {
		assert.Equal(t, versionpkg.Version, c.WrittenBy, c.S3Key)
	}

	out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.NoError(t, err, out)
}
