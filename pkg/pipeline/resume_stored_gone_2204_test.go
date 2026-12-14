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

// TestRefuseNoStoredFiles_OverTheCap pins #2204. The #1959 guard refused a
// resume whose source held none of the files its upload stored, and nothing
// short of that, so with one of them there the resume left out every other
// one and deleted the objects that held them. A resume whose source lacks
// more of them than sync's cap allows is refused now, with the cap the sync
// ran with, which the resume state saves, or the default 50%. At the cap it
// goes ahead, as a sync does, and a cap of 100 turns the check off.
func TestRefuseNoStoredFiles_OverTheCap(t *testing.T) {
	for _, tc := range []struct {
		name    string
		present int // of the 10 stored files, how many are there
		pct     int
		cycle   string
		limit   string // the cap, as the refusal names it; "" when it goes ahead
	}{
		{"half there", 5, 0, "", ""},
		{"four there", 4, 0, "", "over the default 50% cap"},
		{"one there", 1, 0, "", "over the default 50% cap"},
		{"four there, a sync's 60% cap", 4, 60, resume.CycleSync, ""},
		{"three there, a sync's 60% cap", 3, 60, resume.CycleSync,
			"over the 60% cap the sync ran with (--max-delete-percent)"},
		{"six there, a watch path's 30% cap", 6, 30, resume.CycleGhostship,
			"over the 30% cap of the watch path (max_delete_percent)"},
		{"one there, the cap off", 1, 100, resume.CycleSync, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := t.TempDir()
			slash := filepath.ToSlash(src)
			m := &manifest.Manifest{SourcePath: slash}
			for i := range 10 {
				m.Files = append(m.Files, manifest.FileEntry{Path: fmt.Sprintf("%s/sub/f%d", slash, i),
					S3Key: "uploads/u/shard-0/chunk-0.tar.zst"})
			}
			require.NoError(t, os.Mkdir(filepath.Join(src, "sub"), 0o700))
			for i := range tc.present {
				require.NoError(t, os.WriteFile(filepath.Join(src, "sub", fmt.Sprintf("f%d", i)), nil, 0o600))
			}
			p := &Pipeline{config: &PipelineConfig{S3Bucket: "bkt", S3Prefix: "p/", UploadID: "u",
				MaxDeletePercent: tc.pct, SyncCycle: tc.cycle}, resumeSource: slash, resumeIdx: newResumeIndex(m)}

			err := p.refuseNoStoredFiles()
			if tc.limit == "" {
				assert.NoError(t, err)
				return
			}
			var refused *StoredFilesGoneError
			require.ErrorAs(t, err, &refused)
			gone := 10 - tc.present
			assert.Len(t, refused.Gone, gone)
			assert.Contains(t, err.Error(), fmt.Sprintf("refusing to resume upload u: %d of the 10 files it stored from "+
				"%s are not there now, %s: sub/f%d, ", gone, slash, tc.limit, tc.present))
			if gone > 5 {
				assert.Contains(t, err.Error(), fmt.Sprintf(", sub/f%d and %d more.", tc.present+4, gone-5))
			} else {
				assert.Contains(t, err.Error(), "sub/f9. The resume would leave them out")
			}
			assert.Contains(t, err.Error(), "nothing was stored or deleted, and the resume state is kept")
			assert.Contains(t, err.Error(), "`cargoship resume clean u`, delete what it stored with "+
				"`cargoship delete s3://bkt/p/uploads/u`")
		})
	}
}
