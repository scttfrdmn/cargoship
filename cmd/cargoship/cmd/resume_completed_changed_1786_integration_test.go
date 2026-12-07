//go:build integration

package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// newTonight adds new-tonight.dat to src, as a file written after an upload
// of it completed.
func newTonight(t *testing.T, src string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(src, "new-tonight.dat"), []byte("cargoship-test 1786 r3 new tonight\n"), 0o600))
}

// otherUpload returns the one upload under prefix other than id, and whether
// its manifest holds name.
func (e *uploadEmulator) otherUpload(t *testing.T, prefix, id, name string) (string, bool) {
	t.Helper()
	ids := uploadIDs(e.keys(t, prefix), prefix)
	require.Len(t, ids, 2, "a new upload is stored beside the completed one: %v", ids)
	other := ids[0]
	if other == id {
		other = ids[1]
	}
	for _, m := range e.manifestsUnder(t, prefix) {
		if m.UploadID != other {
			continue
		}
		return other, slices.ContainsFunc(m.Files, func(f manifest.FileEntry) bool { return filepath.Base(f.Path) == name })
	}
	t.Fatalf("upload %s stored no final manifest", other)
	return "", false
}

// TestResume_ACompletedUploadOfAChangedSourceIsUploadedAgain pins #1786
// review round 3, I1: a resume that finds its upload completed did nothing,
// and exited 0, also once the source had changed since, until `resume clean
// --completed`. A retry or cron loop around `upload --resume` then silently
// stopped backing up. Nothing is done only while the source is unchanged
// since that upload; otherwise the run is a new upload, as with no state, and
// the completed upload's state, which it supersedes, is removed.
func TestResume_ACompletedUploadOfAChangedSourceIsUploadedAgain(t *testing.T) {
	for i, c := range []struct {
		name   string
		marked bool // a run already found the upload completed, and marked its state
		run    func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error)
	}{
		{"upload --resume, state found completed", false, func(t *testing.T, e *uploadEmulator, src, prefix, _ string) (string, error) {
			return e.upload(t, src, prefix, "--resume", "--direct-upload=false")
		}},
		{"upload --resume, state marked completed", true, func(t *testing.T, e *uploadEmulator, src, prefix, _ string) (string, error) {
			return e.upload(t, src, prefix, "--resume", "--direct-upload=false")
		}},
		{"create upload --resume", false, func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error) {
			return e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("completed-changed-1786-r3-%d", i)
			src, id := completedWithLeftState(t, e, prefix)
			if c.marked {
				out, err := e.upload(t, src, prefix, "--resume", "--direct-upload=false")
				require.NoError(t, err, out)
				require.Contains(t, out, "already completed — nothing to resume")
				kept, lerr := resume.LoadState(id)
				require.NoError(t, lerr)
				require.True(t, kept.IsComplete())
			}
			newTonight(t, src)

			out, err := c.run(t, e, src, prefix, id)
			require.NoError(t, err, out)
			t.Log(out)
			assert.NotContains(t, out, "nothing to resume", "the source changed since the upload completed")
			assert.Contains(t, out, "changed since")
			other, holds := e.otherUpload(t, prefix, id, "new-tonight.dat")
			assert.True(t, holds, "new upload %s stores new-tonight.dat", other)
			assert.False(t, resume.StateExists(id), "the new upload supersedes the completed one's state")
			if strings.HasPrefix(c.name, "create") {
				newUploadNamed(t, e, src, prefix, id, other, out) // #1786 review round 7b (c)
			}
		})
	}
}

// manifestHeads is a proxy in front of the emulator that answers a HEAD of
// upload id's final manifest with status for the first n of them (every one
// with n < 0), and counts them all.
func manifestHeads(t *testing.T, e *uploadEmulator, prefix, id string, status, n int) (string, *atomic.Int32) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	key := "/" + e.bucket + "/" + manifest.UploadsPrefix(prefix) + id + "/" + manifest.ManifestFileNameGZ
	var heads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead && r.URL.Path == key {
			if k := heads.Add(1); n < 0 || int(k) <= n {
				w.WriteHeader(status)
				return
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &heads
}

// TestUploadResume_AMarkedStateWhoseManifestCantBeCheckedFails pins #1786
// review round 3, I2: `upload --resume` of a state marked completed, whose
// final manifest's HEAD S3 refused, warned and started a new upload, which
// exited 0 and stored a second copy of the source under a new ID. It fails
// now, as the resume of a state not marked completed does: whether the
// upload completed can't be told.
func TestUploadResume_AMarkedStateWhoseManifestCantBeCheckedFails(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "completed-marked-1786-r3-denied"
	src, id := completedWithLeftState(t, e, prefix)
	out, err := e.upload(t, src, prefix, "--resume", "--direct-upload=false")
	require.NoError(t, err, out)
	before := e.keys(t, prefix)

	proxyURL, heads := manifestHeads(t, e, prefix, id, http.StatusForbidden, -1)
	endpointFor1625(t, proxyURL)
	out, err = e.upload(t, src, prefix, "--resume", "--direct-upload=false")
	require.Positive(t, heads.Load(), "the manifest was never checked:\n%s", out)
	require.Error(t, err, "an upload that may be complete isn't uploaded again:\n%s", out)
	t.Log(err)
	assert.False(t, errors.Is(err, ErrUsage), "exit 1, not 2")
	assert.ErrorContains(t, err, "check whether upload "+id+" already completed")
	assert.NotContains(t, out, "starting a new upload")
	assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded")
	kept, lerr := resume.LoadState(id)
	require.NoError(t, lerr)
	assert.True(t, kept.IsComplete(), "the state is kept, marked")
}

// TestResume_CompletedAfterTheCheck pins #1786 review round 3, N1: a resume
// whose upload completed after the CLI's check of its manifest, which the
// pipeline finds before it uploads anything, does nothing and succeeds, as
// one the check finds. Here the check's HEAD gets 404 and the pipeline's
// finds the manifest. When the source has changed since, `upload --resume`
// fails instead, and says to run it again, which starts a new upload. Round
// 7, N1: and `create upload --resume`, which resumeGuards finds it for.
func TestResume_CompletedAfterTheCheck(t *testing.T) {
	for i, c := range []struct {
		name    string
		changed bool
		run     func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error)
	}{
		{"upload --resume", false, func(t *testing.T, e *uploadEmulator, src, prefix, _ string) (string, error) {
			return e.upload(t, src, prefix, "--resume", "--direct-upload=false")
		}},
		{"cargoship resume", false, func(t *testing.T, _ *uploadEmulator, _, _, id string) (string, error) {
			return runResumeCmd(t, id)
		}},
		{"upload --resume, the source changed", true, func(t *testing.T, e *uploadEmulator, src, prefix, _ string) (string, error) {
			return e.upload(t, src, prefix, "--resume", "--direct-upload=false")
		}},
		// #1786 review round 7, N1: create upload's own check, settled first
		// (round 6), gets the 404, and resumeGuards finds the manifest.
		{"create upload --resume", false, func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error) {
			return e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
		}},
		{"create upload --resume, the directory changed", true, func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error) {
			return e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("completed-after-check-1786-r3-%d", i)
			src, id := completedWithLeftState(t, e, prefix)
			if c.changed {
				newTonight(t, src)
			}
			before := e.keys(t, prefix)
			proxyURL, heads := manifestHeads(t, e, prefix, id, http.StatusNotFound, 1)
			endpointFor1625(t, proxyURL)

			out, err := c.run(t, e, src, prefix, id)
			t.Log(out, err)
			require.GreaterOrEqual(t, heads.Load(), int32(2), "the pipeline checks the manifest again")
			assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded")
			if c.changed {
				require.Error(t, err, "the changed source isn't left unstored in silence:\n%s", out)
				assert.ErrorContains(t, err, "changed since")
				assert.ErrorContains(t, err, "run the same command again")
				out, err = c.run(t, e, src, prefix, id)
				require.NoError(t, err, "run again, it starts the new upload:\n%s", out)
				other, holds := e.otherUpload(t, prefix, id, "new-tonight.dat")
				assert.True(t, holds, "new upload %s stores new-tonight.dat", other)
				return
			}
			require.NoError(t, err, out)
			assert.Contains(t, out, "Upload "+id+" already completed — nothing to resume")
			kept, lerr := resume.LoadState(id)
			require.NoError(t, lerr)
			assert.True(t, kept.IsComplete())
		})
	}
}

// TestCreateUploadResume_ACompletedUploadsJSONLine pins #1786 review round
// 3, N2: `create upload --resume --progress-format json` printed no line for
// a directory whose upload had already completed, so a script read nothing
// for it. It prints the upload's line with "already_completed": true, as
// `upload --json` does (#1017).
func TestCreateUploadResume_ACompletedUploadsJSONLine(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "completed-create-json-1786-r3"
	src, id := completedWithLeftState(t, e, prefix)

	var stdout, stderr bytes.Buffer
	var err error
	process := captureStdout(t, func() {
		c := NewCreatePipelineCmd()
		c.SetArgs([]string{src, "--bucket", e.bucket, "--region", testRegion, "--prefix", prefix, "--resume",
			"--upload-id", id, "--progress-format", "json", "--workers", "2"})
		c.SetOut(&stdout)
		c.SetErr(&stderr)
		c.SilenceUsage = true
		err = c.Execute()
	})
	require.NoError(t, err, "stdout: %s\nstderr: %s", stdout.String(), stderr.String())
	all := strings.TrimSpace(process + stdout.String())
	require.NotEmpty(t, all, "a line for the directory:\nstderr: %s", stderr.String())
	lines := strings.Split(all, "\n")
	require.Len(t, lines, 1, "one JSON line, for the one directory:\n%s", all)
	var res map[string]any
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &res), "not JSON: %q", lines[0])
	assert.Equal(t, "success", res["status"])
	resolved, rerr := filepath.EvalSymlinks(src) // macOS's temp dir is under a link
	require.NoError(t, rerr)
	assert.Contains(t, []any{src, resolved}, res["source"])
	assert.Equal(t, id, res["upload_id"])
	assert.Equal(t, true, res["already_completed"])
	assert.Equal(t, prefix+"/uploads/"+id+"/"+manifest.ManifestFileNameGZ, res["manifest_key"])
	assert.Contains(t, stderr.String(), "already completed — nothing to resume")
}
