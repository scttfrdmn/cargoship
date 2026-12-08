//go:build integration

package cmd

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// retireDuringStartup is a transport in front of the emulator that runs
// check once, at the first read of an upload's partial manifest. Every
// resume reads it at its start, before its pipeline saves the state again.
type retireDuringStartup struct {
	next  http.RoundTripper
	once  sync.Once
	check func()
}

func (r *retireDuringStartup) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodGet && strings.Contains(req.URL.Path, "manifest.partial") {
		r.once.Do(r.check)
	}
	return r.next.RoundTrip(req)
}

// TestResumes_KeepAFailedCycleStateFromTheStart pins #1924 review round 3's
// I1. A ghostship agent leaves alone a failed cycle's state saved within
// retireQuietPeriod, since a resume of it may be running. But a resume saves
// the state first at its pipeline's first stored chunk or 30-second tick.
// Before that come its checks, its budget gate and the download of its
// partial manifest, all with the state's old save time. So an agent cycle
// that completed then removed the state, and its parent snapshot, under the
// resume. Each resume saves the state as soon as it has loaded it.
func TestResumes_KeepAFailedCycleStateFromTheStart(t *testing.T) {
	for _, tc := range []struct {
		name string
		// resume resumes the failed cycle's upload id, which builds on the
		// dataset's first version, parent (a file of its manifest).
		resume func(t *testing.T, a *retireAgent1907, id, parent string) (string, error)
	}{
		{"cargoship resume", func(t *testing.T, _ *retireAgent1907, id, _ string) (string, error) {
			return runResumeCmd(t, id, "--ignore-budget")
		}},
		{"upload --resume", func(t *testing.T, a *retireAgent1907, _, parent string) (string, error) {
			return a.e.upload(t, a.src, a.prefix(), "--resume", "--incremental", "--prev-manifest", parent)
		}},
		{"create upload --resume", func(t *testing.T, a *retireAgent1907, id, _ string) (string, error) {
			return runCreateUploadDirs(t, a.e, a.src, "--prefix", a.prefix(), "--resume", "--upload-id", id,
				"--ignore-budget")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newRetireAgent1907(t, "gs-resume-start-1924")
			require.NoError(t, a.cycle(t, substrateURL), "the first version")
			first := storedManifests(t, a.e, a.prefix())
			require.Len(t, first, 1)
			parent := a.e.prevManifestFile(t, a.prefix(), first[0].UploadID)
			rewriteVersion(t, a.src, "v2")
			id := a.failedCycle(t) // its state saved more than retireQuietPeriod ago
			require.True(t, snapshotSaved(t, id))

			// The agent's check after a cycle of the watch path that completed.
			p := syncRunParams{bucket: a.e.bucket, prefix: a.prefix(), writerID: a.writer, sourcePath: a.src, s3Client: a.e.s3}
			list := tempList1924(t)
			var ran, kept bool
			hook := &retireDuringStartup{next: http.DefaultTransport, check: func() {
				states, _, err := listFailedCycleStates()
				if err != nil {
					t.Error(err)
					return
				}
				retireFailedCycles(context.Background(), slog.New(slog.DiscardHandler), []cycleRun{{p: p, completed: true}},
					states, list)
				snap, err := resume.LoadParentSnapshot(id)
				ran, kept = true, err == nil && snap != nil && resume.StateExists(id)
			}}
			t.Setenv("AWS_ENDPOINT_URL", proxiedEndpoint(t, hook))
			cargoconfig.ClearGlobalCache()
			t.Cleanup(cargoconfig.ClearGlobalCache)

			out, err := tc.resume(t, a, id, parent)
			require.True(t, ran, "the agent's check ran during the resume's start:\n%s", out)
			assert.True(t, kept, "the state and its snapshot are kept under the resume")
			assert.Empty(t, list.Uploads, "and its upload isn't recorded as unfinished")
			require.NoError(t, err, out)
			m, err := manifest.DownloadFromS3(context.Background(), a.e.s3, a.e.bucket, a.prefix(), id)
			require.NoError(t, err, "the resume completes the upload:\n%s", out)
			assert.Equal(t, id, m.UploadID)
		})
	}
}
