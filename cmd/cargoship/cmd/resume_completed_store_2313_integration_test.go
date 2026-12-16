//go:build integration

package cmd

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestUploadResume_ACompletedUploadKeepsItsStoreSettings pins #2313's review:
// a resume of an unfinished upload refuses a --tag-chunks, --enable-dedup or
// --no-file-checksums other than the upload's (resumeStoreSettings), but the
// checks of one found completed with its source unchanged (completedKept)
// didn't, so `upload --resume --tag-chunks` of a completed untagged upload
// said there was nothing to upload and exited 0, with none of its chunks
// tagged. Each exits 2 now, as for an unfinished upload, whether the state
// is found completed or was marked so.
func TestUploadResume_ACompletedUploadKeepsItsStoreSettings(t *testing.T) {
	tagged := func(cfg *pipeline.PipelineConfig) { cfg.TagChunks = true }
	for i, c := range []struct {
		name  string
		set   func(*pipeline.PipelineConfig) // the upload's settings; nil for none
		args  []string
		usage string // in the exit-2 refusal; "" when the run exits 0
	}{
		{"--tag-chunks on an upload started without it", nil, []string{"--tag-chunks"},
			"was started without --tag-chunks"},
		{"--tag-chunks=false on a --tag-chunks upload", tagged, []string{"--tag-chunks=false"},
			"was started with --tag-chunks, and --tag-chunks=false"},
		{"--enable-dedup on an upload started without it", nil, []string{"--enable-dedup"},
			"was started without --enable-dedup"},
		{"--no-file-checksums on an upload with them", nil, []string{"--no-file-checksums"},
			"was started without --no-file-checksums"},
		{"its own --tag-chunks", tagged, []string{"--tag-chunks"}, ""},
		{"none of the flags", tagged, nil, ""},
	} {
		for _, marked := range []bool{false, true} {
			name := c.name + ", state found completed"
			if marked {
				name = c.name + ", state marked completed"
			}
			t.Run(name, func(t *testing.T) {
				e := newUploadEmulator(t)
				prefix := fmt.Sprintf("completed-store-2313-%d-%t", i, marked)
				src, id := completedWithLeftStateWith(t, e, prefix, c.set)
				if marked {
					require.NoError(t, resume.MarkCompleted(id), "as an earlier run that found it completed marks it")
				}
				classResumeOfCompleted(t, e, src, prefix, id, false, marked, c.args, c.usage)
			})
		}
	}
}
