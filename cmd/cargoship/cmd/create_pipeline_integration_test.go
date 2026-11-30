//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// runCreateUpload runs `cargoship create upload ARGS...` in-process against the
// emulator bucket.
func (e *uploadEmulator) createUpload(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	c := NewCreatePipelineCmd()
	c.SetArgs(append(args, "--bucket", e.bucket, "--region", testRegion, "--quiet", "--progress-format", "text", "--workers", "2"))
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	err := c.Execute()
	return out.String(), err
}

// manifestsUnder returns every final manifest stored under prefix.
func (e *uploadEmulator) manifestsUnder(t *testing.T, prefix string) []*manifest.Manifest {
	t.Helper()
	var ms []*manifest.Manifest
	for _, k := range e.keys(t, prefix) {
		if !strings.HasSuffix(k, "/"+manifest.ManifestFileNameGZ) {
			continue
		}
		parts := strings.Split(k, "/")
		id := parts[len(parts)-2]
		m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
		require.NoError(t, err, "manifest %s", k)
		ms = append(ms, m)
	}
	return ms
}

// TestCreateUpload_RecordsChecksumsAndFrames pins #1038: `create upload` built
// its PipelineConfig without FileChecksums or FrameSize, so its archives had no
// per-file checksums and no frame index, unlike upload's. It now starts from
// pipeline.DefaultUploadConfig like every other archive-writing command.
func TestCreateUpload_RecordsChecksumsAndFrames(t *testing.T) {
	e := newUploadEmulator(t)
	src := t.TempDir()
	plantChunkedSource(t, src, "create-1038")
	prefix := "create-1038"
	out, err := e.createUpload(t, src, "--prefix", prefix)
	require.NoError(t, err, out)

	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1, "one upload, one manifest")
	m := ms[0]
	require.Len(t, m.Files, 2)
	for _, f := range m.Files {
		assert.NotEmpty(t, f.Checksum, "%s: no per-file checksum recorded", f.Path)
	}
	assert.Contains(t, m.FormatFeatures, manifest.FormatFeatureFrames, "no frame index recorded")
}

// plantChunkedSource writes files large enough (>5 MiB on average) that the
// pipeline packs them into chunks rather than taking the direct path, which
// records no frames.
func plantChunkedSource(t *testing.T, dir, tag string) {
	t.Helper()
	for i := 0; i < 2; i++ {
		body := []byte(strings.Repeat(fmt.Sprintf("cargoship-test %s file %d ", tag, i), 300_000))
		require.NoError(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%d.dat", i)), body, 0o600))
	}
}
