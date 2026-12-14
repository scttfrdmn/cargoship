//go:build integration

package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResumes_LeaveExcludedFilesOutOfTheirPlan pins #2197. A resume of a sync
// works out again the files its version stores (#1959 review round 1), with
// the scan `upload --incremental` plans by, which took no exclusions. So a
// resume of a `sync --exclude` counted the files the sync excludes, and said
// the source had changed since the interruption when nothing had: "it now
// stores 2003 files ... (it was 2000 and 0)". The pipeline still kept them
// out. The plan now leaves out what the sync's patterns match, as the sync's
// own scan does.
func TestResumes_LeaveExcludedFilesOutOfTheirPlan(t *testing.T) {
	for _, rc := range replanResumes {
		t.Run(rc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("resume-exclude-2197-%d", time.Now().UnixNano())
			v := newTwoVersions(t, e, prefix)
			changed := rewriteVersion(t, v.src, "v3")
			for i := range 3 {
				require.NoError(t, os.WriteFile(filepath.Join(v.src, fmt.Sprintf("run-%d.log", i)),
					[]byte("cargoship-test excluded log\n"), 0o600))
			}
			require.NoError(t, os.Mkdir(filepath.Join(v.src, "#recycle"), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(v.src, "#recycle", "old.dat"),
				[]byte("cargoship-test excluded recycle bin\n"), 0o600))
			id := fmt.Sprintf("20261213-%016x", time.Now().UnixNano())
			e.interruptedUploadWith(t, v.src, prefix, id, func(cfg *pipeline.PipelineConfig) {
				cfg.SyncType, cfg.PreviousUploadID = manifest.SyncTypeIncremental, v.parent
				cfg.IncludeOnlyFiles = changed
				cfg.DatasetID, cfg.VersionOrdinal = v.datasetID, 3
				cfg.AllowMixedRoots = new(bool)
				cfg.SyncCycle = resume.CycleSync
				cfg.ExcludePatterns = []string{"*.log", "#recycle"}
			})

			out, err := rc.resume(t, e, v.src, prefix, id)
			require.NoError(t, err, out)
			assert.NotContains(t, out, "changed since upload "+id+" was interrupted",
				"only files the sync excludes were added, so the plan made again is the one the interrupted run had")

			m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
			require.NoError(t, err, out)
			assert.Len(t, m.Files, len(changed), "the version stores the files that changed")
			for _, f := range m.Files {
				assert.False(t, strings.HasSuffix(f.Path, ".log") || strings.Contains(f.Path, "#recycle"),
					"an excluded file is stored: %s", f.Path)
			}
		})
	}
}
