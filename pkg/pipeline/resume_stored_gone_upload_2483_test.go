package pipeline

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestRefuseNoStoredFiles_NamesTheCommandThatSavedTheCap pins #2483's review
// round 2: since `upload --incremental --max-delete-percent` sets the cap a
// resume holds the files it stored to (#2204), its state saves a cap and no
// cycle. The refusal took every saved cap for a sync's, so it named "the cap
// the sync ran with" for an upload. It names the upload now, and a sync's and
// a watch path's as before.
func TestRefuseNoStoredFiles_NamesTheCommandThatSavedTheCap(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cycle string
		limit string
	}{
		{"an upload --incremental's", "",
			"over the 40% cap the upload ran with (upload --incremental --max-delete-percent)"},
		{"a sync's", resume.CycleSync, "over the 40% cap the sync ran with (--max-delete-percent)"},
		{"a watch path's", resume.CycleGhostship, "over the 40% cap of the watch path (max_delete_percent)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := t.TempDir()
			slash := filepath.ToSlash(src)
			m := &manifest.Manifest{SourcePath: slash}
			for i := range 10 {
				m.Files = append(m.Files, manifest.FileEntry{Path: fmt.Sprintf("%s/f%d", slash, i),
					S3Key: "uploads/u/shard-0/chunk-0.tar.zst"})
			}
			for i := range 5 { // half of them gone: over a 40% cap
				require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("f%d", i)), nil, 0o600))
			}
			p := &Pipeline{config: &PipelineConfig{S3Bucket: "bkt", S3Prefix: "p/", UploadID: "u",
				MaxDeletePercent: 40, SyncCycle: tc.cycle}, resumeSource: slash, resumeIdx: newResumeIndex(m)}

			err := p.refuseNoStoredFiles()
			var refused *StoredFilesGoneError
			require.ErrorAs(t, err, &refused)
			assert.Contains(t, err.Error(), "5 of the 10 files it stored from "+slash+" are not there now, "+tc.limit+": ")
			if tc.cycle == "" {
				assert.NotContains(t, err.Error(), "sync")
			}
		})
	}
}
