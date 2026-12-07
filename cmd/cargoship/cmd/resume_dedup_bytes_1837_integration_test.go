//go:build integration

package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// dedupCopies is how many copies of one file dedupSource adds.
const dedupCopies = 200

// dedupSource is interruptedSource, three chunks of incompressible files,
// with dedupCopies copies of its first file, which --enable-dedup stores
// once. It returns the source and the bytes its distinct files hold.
func dedupSource(t *testing.T) (string, int64) {
	t.Helper()
	src := interruptedSource(t)
	data, err := os.ReadFile(filepath.Join(src, "f0000.dat"))
	require.NoError(t, err)
	for i := 0; i < dedupCopies; i++ {
		require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("g%04d.dat", i)), data, 0o600))
	}
	return src, interruptedFiles * int64(len(data))
}

// TestResume_DedupRecordsWhatAnUninterruptedRunDoes pins #1837. A resumed
// --enable-dedup upload recorded its final manifest's TotalBytes in the
// budget ledger, which counts every duplicate's size, though each is stored
// once. The same upload uninterrupted records the bytes its objects hold. The
// ledger of an interrupted, then resumed, upload is now the uninterrupted
// run's.
func TestResume_DedupRecordsWhatAnUninterruptedRunDoes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		resume func(t *testing.T, e *uploadEmulator, src, prefix, id, project string) (string, error)
	}{
		{"cargoship resume", func(t *testing.T, _ *uploadEmulator, _, _, id, _ string) (string, error) {
			return runResumeCmd(t, id)
		}},
		{"upload --resume", func(t *testing.T, e *uploadEmulator, src, prefix, _, project string) (string, error) {
			return e.upload(t, src, prefix, "--resume", "--enable-dedup", "--project", project)
		}},
		// #1795 has create upload --resume take the state's settings, dedup
		// among them, so it records what the other two do.
		{"create upload --resume", func(t *testing.T, e *uploadEmulator, src, prefix, id, project string) (string, error) {
			return e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id,
				"--project", project, "--ignore-budget")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			useBudgetStore(t)
			src, distinct := dedupSource(t)
			const whole, resumed = "dedup-1837-whole", "dedup-1837-resumed"
			runBudgetCmd(t, "set", whole, "--volume", "1")
			runBudgetCmd(t, "set", resumed, "--volume", "1")

			// The same upload, uninterrupted, with the interrupted run's chunking.
			stamp := time.Now().UnixNano()
			out, err := e.upload(t, src, fmt.Sprintf("dedup-1837-whole-%d", stamp), "--enable-dedup",
				"--direct-upload=false", "--shard-count", "2", "--project", whole)
			require.NoError(t, err, out)
			want := recordedVolumeGB(t, whole)
			require.InEpsilon(t, float64(distinct)/(1<<30), want, 1e-9,
				"an uninterrupted dedup upload records each distinct file once")

			prefix := fmt.Sprintf("dedup-1837-resumed-%d", stamp)
			id := fmt.Sprintf("20261207-%016x", stamp)
			e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) {
				cfg.ProjectID = resumed
				cfg.EnableDeduplication = true
			})
			out, err = tc.resume(t, e, src, prefix, id, resumed)
			require.NoError(t, err, out)

			m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
			require.NoError(t, err)
			require.Len(t, m.Files, interruptedFiles+dedupCopies)
			dups := 0
			for _, f := range m.Files {
				if f.IsDuplicate {
					dups++
				}
			}
			require.Equal(t, dedupCopies, dups, "the copies are recorded as duplicates")
			require.Greater(t, m.TotalBytes, distinct, "the manifest's total counts the duplicates")
			assert.InEpsilon(t, want, recordedVolumeGB(t, resumed), 1e-9,
				"the resumed upload records what the uninterrupted one does, not the manifest's total")
		})
	}
}
