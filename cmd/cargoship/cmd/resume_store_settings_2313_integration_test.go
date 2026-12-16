//go:build integration

package cmd

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/lifecycle"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestUploadResume_KeepsTheUploadsStoreSettings pins #2313. `upload --resume`
// took --tag-chunks, --enable-dedup and --no-file-checksums from its own
// flags, not from the state of the upload it resumed, which records them. So
// a resume without --tag-chunks of a --tag-chunks upload stored the rest of
// its chunks untagged, which a lifecycle rule never moves, and exited 0
// without a word; and so for deduplication and per-file checksums.
// `cargoship resume` and `create upload --resume` keep them
// (pipeline.ApplyUploadSettings). Now `upload --resume` keeps them too, and
// a flag that asks for another value exits 2, as keptOnResume refuses one
// for the other settings a resume keeps.
func TestUploadResume_KeepsTheUploadsStoreSettings(t *testing.T) {
	startedWith := func(cfg *pipeline.PipelineConfig) {
		cfg.TagChunks, cfg.EnableDeduplication, cfg.FileChecksums = true, true, false
	}

	t.Run("kept without the flags", func(t *testing.T) {
		e := newUploadEmulator(t)
		src := interruptedSource(t)
		prefix := fmt.Sprintf("resume-2313-kept-%d", time.Now().UnixNano())
		id := fmt.Sprintf("20261214-%016x", time.Now().UnixNano())
		e.interruptedUploadWith(t, src, prefix, id, startedWith)

		out, err := e.upload(t, src, prefix, "--resume")
		require.NoError(t, err, out)
		m := e.assertResumedWhole(t, prefix, id)
		chunks := e.chunkKeys(t, prefix)
		require.Len(t, chunks, len(m.Chunks), "every chunk the manifest names is stored")
		for _, k := range chunks {
			assert.Equal(t, lifecycle.ChunkTagValue, e.tags(t, k)[lifecycle.ChunkTagKey],
				"a resume of a --tag-chunks upload tags the chunks it stores too: %s", k)
		}
		assert.NotNil(t, m.Deduplication, "a resume of an --enable-dedup upload deduplicates the rest")
		var checksummed int
		for _, f := range m.Files {
			if f.Checksum != "" {
				checksummed++
			}
		}
		assert.Zero(t, checksummed, "a resume of a --no-file-checksums upload records no per-file checksum")
	})

	t.Run("another value refused", func(t *testing.T) {
		e := newUploadEmulator(t)
		src := interruptedSource(t)
		prefix := fmt.Sprintf("resume-2313-on-%d", time.Now().UnixNano())
		id := fmt.Sprintf("20261214-%016x", time.Now().UnixNano())
		e.interruptedUploadWith(t, src, prefix, id, startedWith)

		for _, flag := range []string{"--tag-chunks=false", "--enable-dedup=false", "--no-file-checksums=false"} {
			out, err := e.upload(t, src, prefix, "--resume", flag)
			require.ErrorIs(t, err, ErrUsage, "%s asks for another setting than the upload's: exit 2\n%s", flag, out)
			assert.Contains(t, err.Error(), id, "the refusal names the upload")
			assert.Contains(t, err.Error(), "resume it without "+flag+",", "and how to resume it")
		}
	})

	t.Run("started without them", func(t *testing.T) {
		e := newUploadEmulator(t)
		src := interruptedSource(t)
		prefix := fmt.Sprintf("resume-2313-off-%d", time.Now().UnixNano())
		id := fmt.Sprintf("20261214-%016x", time.Now().UnixNano())
		e.interruptedUploadWith(t, src, prefix, id, func(*pipeline.PipelineConfig) {})

		for _, flag := range []string{"--tag-chunks", "--enable-dedup", "--no-file-checksums"} {
			out, err := e.upload(t, src, prefix, "--resume", flag)
			require.ErrorIs(t, err, ErrUsage, "%s asks for another setting than the upload's: exit 2\n%s", flag, out)
			assert.Contains(t, err.Error(), id, "the refusal names the upload")
			assert.Contains(t, err.Error(), "resume it without "+flag+",", "and how to resume it")
		}

		// The upload's own settings, passed, are no refusal.
		out, err := e.upload(t, src, prefix, "--resume", "--tag-chunks=false", "--enable-dedup=false",
			"--no-file-checksums=false")
		require.NoError(t, err, out)
		m := e.assertResumedWhole(t, prefix, id)
		for _, k := range e.chunkKeys(t, prefix) {
			assert.Empty(t, e.tags(t, k), "an upload started without --tag-chunks stays untagged: %s", k)
		}
		assert.Nil(t, m.Deduplication)
		for _, f := range m.Files {
			require.NotEmpty(t, f.Checksum, "an upload started with per-file checksums records them all: %s", f.Path)
		}
	})
}

// assertResumedWhole checks that upload id under prefix completed with every
// file of interruptedSource, and returns its manifest.
func (e *uploadEmulator) assertResumedWhole(t *testing.T, prefix, id string) *manifest.Manifest {
	t.Helper()
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	require.Len(t, m.Files, interruptedFiles, "the resume completes the upload")
	return m
}

// chunkKeys lists the chunk objects under prefix.
func (e *uploadEmulator) chunkKeys(t *testing.T, prefix string) []string {
	t.Helper()
	var chunks []string
	for _, k := range e.keys(t, prefix) {
		if strings.Contains(k, "/shard-") {
			chunks = append(chunks, k)
		}
	}
	require.NotEmpty(t, chunks, "the upload is chunked")
	return chunks
}
