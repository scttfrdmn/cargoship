//go:build integration

package cmd

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestUploadResume_KeepsTheUploadsChunkSettings pins #2386. `upload --resume`
// took --compression-level, --shard-strategy and --frame-size from its own
// flags, not from the state of the upload it resumed, which records them. So
// a resume without the flags of a `--compression-level 19 --frame-size 64KiB`
// upload stored the rest of its chunks content-aware at 16 MiB frames, and the
// upload's recorded settings no longer described all of its chunks.
// `cargoship resume` and `create upload --resume` keep them
// (pipeline.ApplyUploadSettings), and #2313 made `upload --resume` keep
// --tag-chunks, --enable-dedup and --no-file-checksums. Now it keeps these
// three too, and a flag that asks for another value exits 2.
func TestUploadResume_KeepsTheUploadsChunkSettings(t *testing.T) {
	const level = 19
	startedWith := func(cfg *pipeline.PipelineConfig) {
		cfg.CompressionLevel, cfg.ShardStrategy, cfg.FrameSize = level, pipeline.ShardStrategyHash, pipeline.MinFrameSize
	}
	interrupted := func(t *testing.T, name string, set func(*pipeline.PipelineConfig)) (e *uploadEmulator, src, prefix, id string) {
		t.Helper()
		e = newUploadEmulator(t)
		src = interruptedSource(t)
		prefix = fmt.Sprintf("resume-2386-%s-%d", name, time.Now().UnixNano())
		id = fmt.Sprintf("20261214-%016x", time.Now().UnixNano())
		e.interruptedUploadWith(t, src, prefix, id, set)
		return e, src, prefix, id
	}
	refused := func(t *testing.T, e *uploadEmulator, src, prefix, id string, flags [][]string) {
		t.Helper()
		before := e.keys(t, prefix)
		for _, flag := range flags {
			out, err := e.upload(t, src, prefix, append([]string{"--resume"}, flag...)...)
			require.ErrorIs(t, err, ErrUsage, "%v asks for another setting than the upload's: exit 2\n%s", flag, out)
			assert.Contains(t, err.Error(), id, "the refusal names the upload")
			assert.Contains(t, err.Error(), "resume it without "+flag[0]+",", "and how to resume it")
			assert.Contains(t, err.Error(), "--force-restart", "or start a new upload")
		}
		after := e.keys(t, prefix)
		slices.Sort(before)
		slices.Sort(after)
		assert.Equal(t, before, after, "a refused resume stores nothing")
	}

	t.Run("kept without the flags", func(t *testing.T) {
		e, src, prefix, id := interrupted(t, "kept", startedWith)

		out, err := e.upload(t, src, prefix, "--resume")
		require.NoError(t, err, out)
		m := e.assertResumedWhole(t, prefix, id)
		require.Len(t, m.Chunks, 3, "interruptedSource is three chunks")
		for _, c := range m.Chunks {
			assert.Greater(t, len(c.Frames), 1,
				"a resume of a --frame-size 64KiB upload frames the chunks it stores at 64 KiB too, not 16 MiB: %s", c.S3Key)
		}
		assert.Equal(t, level, m.CompressionLevel,
			"and compresses them at the upload's --compression-level, so the manifest's level is it")
	})

	t.Run("another value refused", func(t *testing.T) {
		e, src, prefix, id := interrupted(t, "on", startedWith)
		refused(t, e, src, prefix, id, [][]string{
			{"--compression-level", "9"},
			{"--compression-level", "0"},
			{"--shard-strategy", pipeline.ShardStrategyRoundRobin},
			{"--frame-size", "16MiB"},
			{"--frame-size", "0"},
		})

		// The upload's own settings, passed, are no refusal.
		out, err := e.upload(t, src, prefix, "--resume", "--compression-level", fmt.Sprint(level),
			"--shard-strategy", pipeline.ShardStrategyHash, "--frame-size", "64KiB")
		require.NoError(t, err, out)
		e.assertResumedWhole(t, prefix, id)
	})

	t.Run("started with the defaults", func(t *testing.T) {
		// DefaultUploadConfig records content-aware compression, no shard
		// strategy, which is round-robin, and 16 MiB frames.
		e, src, prefix, id := interrupted(t, "defaults", func(*pipeline.PipelineConfig) {})
		refused(t, e, src, prefix, id, [][]string{
			{"--compression-level", fmt.Sprint(level)},
			{"--shard-strategy", pipeline.ShardStrategyHash},
			{"--frame-size", "1MiB"},
		})

		out, err := e.upload(t, src, prefix, "--resume", "--compression-level", "0",
			"--shard-strategy", pipeline.ShardStrategyRoundRobin, "--frame-size", "16MiB")
		require.NoError(t, err, out)
		m := e.assertResumedWhole(t, prefix, id)
		for _, c := range m.Chunks {
			assert.LessOrEqual(t, len(c.Frames), 1, "an upload started at 16 MiB frames stays at them: %s", c.S3Key)
		}
	})

	t.Run("a recorded frame size below the minimum", func(t *testing.T) {
		// #2100: a resume frames such an upload at the default, so
		// --frame-size 16MiB asks for what it does, and another size is
		// refused before #2100's warning is said.
		e := newUploadEmulator(t)
		src, _ := tinySource2100(t)
		prefix, id, _ := interruptedAt16Bytes2100(t, e, src)

		out, err := e.upload(t, src, prefix, "--resume", "--frame-size", "1MiB")
		require.ErrorIs(t, err, ErrUsage, out)
		assert.Contains(t, err.Error(), "upload "+id+" was started with a frame size of 16 bytes, below the 64 KiB "+
			"minimum, so a resume frames at 16 MiB, and --frame-size 1048576 (1.0 MiB) would frame the rest of its "+
			"chunks unlike those it stored; resume it without --frame-size, or with --frame-size 16777216 (16 MiB),")
		assert.NotContains(t, out, frameWarning2100, "a refused resume frames nothing")

		out, err = e.upload(t, src, prefix, "--resume", "--frame-size", "16MiB")
		require.NoError(t, err, out)
		assert.Equal(t, 1, strings.Count(out, "upload "+id+"'s state "+frameWarning2100),
			"one warning names the upload and both sizes:\n%s", out)
	})
}
