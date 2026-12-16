package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResumeChunkSettings pins what resumeChunkSettings keeps of a state's
// --compression-level, --shard-strategy and --frame-size, and what it refuses
// (#2386).
func TestResumeChunkSettings(t *testing.T) {
	defaults := chunkSettings{compressionLevel: 0, shardStrategy: pipeline.ShardStrategyRoundRobin,
		frameSize: pipeline.DefaultFrameSize}
	started := &resume.UploadSettings{CompressionLevel: 19, ShardStrategy: pipeline.ShardStrategyHash,
		FrameSize: pipeline.MinFrameSize}
	kept := chunkSettings{compressionLevel: 19, shardStrategy: pipeline.ShardStrategyHash,
		frameSize: pipeline.MinFrameSize}
	for _, tc := range []struct {
		name     string
		settings *resume.UploadSettings
		asked    chunkSettings
		changed  []string
		want     chunkSettings
		refusal  string // a part of the refusal, "" for none
	}{
		{name: "a state with no settings takes the flags", asked: kept, changed: []string{"compression-level"},
			want: kept},
		{name: "kept without the flags", settings: started, asked: defaults, want: kept},
		{name: "the upload's own values, passed", settings: started, asked: kept,
			changed: []string{"compression-level", "shard-strategy", "frame-size"}, want: kept},
		{name: "another level", settings: started, asked: chunkSettings{compressionLevel: 3,
			shardStrategy: pipeline.ShardStrategyHash, frameSize: pipeline.MinFrameSize},
			changed: []string{"compression-level"},
			refusal: "was started with --compression-level 19, and --compression-level 3 would compress the rest of " +
				"its chunks unlike those it stored; resume it without --compression-level, or with " +
				"--compression-level 19, or use --force-restart"},
		{name: "content-aware", settings: started, asked: chunkSettings{compressionLevel: 0,
			shardStrategy: pipeline.ShardStrategyHash, frameSize: pipeline.MinFrameSize},
			changed: []string{"compression-level"},
			refusal: "was started with --compression-level 19, and --compression-level 0 (content-aware) would compress"},
		{name: "another strategy", settings: started, asked: chunkSettings{compressionLevel: 19,
			shardStrategy: pipeline.ShardStrategySize, frameSize: pipeline.MinFrameSize},
			changed: []string{"shard-strategy"},
			refusal: "was started with --shard-strategy hash, and --shard-strategy size would assign the rest of its " +
				"chunks to its shards unlike those it stored; resume it without --shard-strategy, or with " +
				"--shard-strategy hash,"},
		{name: "another frame size", settings: started, asked: chunkSettings{compressionLevel: 19,
			shardStrategy: pipeline.ShardStrategyHash, frameSize: 0},
			changed: []string{"frame-size"},
			refusal: "was started with --frame-size 65536 (64 KiB), and --frame-size 0 (no frame index) would frame " +
				"the rest of its chunks unlike those it stored; resume it without --frame-size, or with " +
				"--frame-size 65536 (64 KiB),"},
		{name: "a recorded strategy of none is round-robin", settings: &resume.UploadSettings{FrameSize: pipeline.DefaultFrameSize},
			asked: defaults, changed: []string{"shard-strategy"}, want: defaults},
		{name: "a recorded strategy of none refuses another", settings: &resume.UploadSettings{FrameSize: pipeline.DefaultFrameSize},
			asked: kept, changed: []string{"shard-strategy"},
			refusal: "was started with --shard-strategy round-robin, and --shard-strategy hash"},
		{name: "a recorded frame size below the minimum frames at the default",
			settings: &resume.UploadSettings{FrameSize: 16}, asked: defaults, changed: []string{"frame-size"},
			want: defaults},
		{name: "a recorded frame size below the minimum refuses another",
			settings: &resume.UploadSettings{FrameSize: 16},
			asked:    chunkSettings{shardStrategy: pipeline.ShardStrategyRoundRobin, frameSize: pipeline.MinFrameSize},
			changed:  []string{"frame-size"},
			refusal: "was started with a frame size of 16 bytes, below the 64 KiB minimum, so a resume frames at " +
				"16 MiB, and --frame-size 65536 (64 KiB) would frame"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &resume.UploadState{UploadID: "u-2386", Settings: tc.settings}
			changed := func(flag string) bool {
				for _, c := range tc.changed {
					if c == flag {
						return true
					}
				}
				return false
			}
			got, err := resumeChunkSettings(state, tc.asked, changed, resumeAsked{}.restart())
			if tc.refusal != "" {
				require.ErrorIs(t, err, ErrUsage)
				assert.Contains(t, err.Error(), "upload u-2386 "+tc.refusal)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
