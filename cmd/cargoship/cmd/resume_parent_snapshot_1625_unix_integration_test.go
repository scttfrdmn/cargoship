//go:build integration && unix

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// interruptedUploadCmd runs `cargoship upload SRC s3://bucket/prefix ARGS...`
// in-process, through a proxy that holds every chunk after the first, and
// stops it with SIGTERM once its resume state is saved, as Ctrl-C would
// (#1244). It returns the ID of the interrupted upload.
func (e *uploadEmulator) interruptedUploadCmd(t *testing.T, src, prefix string, args ...string) string {
	t.Helper()
	return e.interruptedUploadCmdVia(t, substrateURL, src, prefix, args...)
}

// interruptedUploadCmdVia is interruptedUploadCmd with upstream, the
// emulator or a proxy in front of it, behind the proxy that holds the chunks
// (#2081). The commands after it go to the emulator.
func (e *uploadEmulator) interruptedUploadCmdVia(t *testing.T, upstream, src, prefix string, args ...string) string {
	t.Helper()
	target, err := url.Parse(upstream)
	require.NoError(t, err)
	hold := &holdAfterFirstChunk{next: http.DefaultTransport}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = hold
	// A held request waits for its context, which the server doesn't cancel
	// when the client goes before the server read the body: release ends it.
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(release) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		go func() {
			select {
			case <-release:
				cancel()
			case <-ctx.Done():
			}
		}()
		proxy.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(func() { releaseAll(); srv.Close() })
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
	// The commands cache their S3 client per bucket; a cached one skips the proxy.
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)

	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := e.upload(t, src, prefix, args...)
		done <- result{out, err}
	}()
	saved := func() bool {
		states, _, err := resume.ListStates()
		if err != nil {
			return false
		}
		for _, s := range states {
			if s.Bucket == e.bucket && s.Prefix == prefix {
				return true
			}
		}
		return false
	}
	require.Eventually(t, func() bool { return hold.heldRequests() > 0 && saved() }, 60*time.Second, 20*time.Millisecond,
		"the upload must store its first chunk, and save its state, with a second chunk to hold")
	// Without this, a SIGTERM the upload's handler doesn't take ends the test binary.
	keep := make(chan os.Signal, 1)
	signal.Notify(keep, syscall.SIGTERM)
	defer signal.Stop(keep)
	require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGTERM))
	var r result
	select {
	case r = <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("the upload did not return after SIGTERM")
	}
	releaseAll()
	var interrupted *InterruptedError
	require.True(t, errors.As(r.err, &interrupted), "want an interrupted upload: %v\n%s", r.err, r.out)
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(interrupted.UploadID, io.Discard) })

	t.Setenv("AWS_ENDPOINT_URL", substrateURL)
	cargoconfig.ClearGlobalCache()
	return interrupted.UploadID
}

// TestResume_ComparesTheParentWithItsStateWhenTheUploadStarted pins #1625's
// snapshot. `cargoship resume` checked the version an interrupted `upload
// --incremental` builds on against the version as it found it when the
// resume started, so a delete or rewrite of it after the interruption, before
// the resume, wasn't seen: the resume recorded a version chained to a
// manifest that was rewritten, or to one that had lost data, and exited 0.
// The upload now saves the version's stored state when it starts, and the
// resume compares the version with that. #1625's review: `upload --resume
// --incremental` took a new snapshot instead, so it missed the same changes.
// It now goes through the same check.
func TestResume_ComparesTheParentWithItsStateWhenTheUploadStarted(t *testing.T) {
	for _, cmd := range []struct {
		name   string
		resume func(t *testing.T, e *uploadEmulator, v twoVersions, prev, id string) (string, error)
	}{
		{"cargoship resume", func(t *testing.T, _ *uploadEmulator, _ twoVersions, _, id string) (string, error) {
			return runResumeCmd(t, id)
		}},
		{"upload --resume", func(t *testing.T, e *uploadEmulator, v twoVersions, prev, _ string) (string, error) {
			return e.upload(t, v.src, v.prefix, "--resume", "--incremental", "--prev-manifest", prev, "--direct-upload=false")
		}},
	} {
		for i, c := range parentChanges {
			t.Run(cmd.name+"/"+c.name+" before the resume", func(t *testing.T) {
				e := newUploadEmulator(t)
				v := newTwoVersions(t, e, fmt.Sprintf("resume-parent-1625-snap-%s-%d", strings.Fields(cmd.name)[1], i))
				rewriteVersion(t, v.src, "v3")
				prev := e.prevManifestFile(t, v.prefix, v.parent)
				id := e.interruptedUploadCmd(t, v.src, v.prefix, "--incremental", "--prev-manifest", prev, "--direct-upload=false")
				require.NoError(t, c.act(t, e, v.prefix, v.parent)())
				before := e.keys(t, v.prefix+"/uploads/"+id)

				out, err := cmd.resume(t, e, v, prev, id)
				require.Error(t, err, "a resume must not record a version on a parent that changed since the upload started: %s", out)
				assert.NotContains(t, versionsUnder(t, e, v.prefix), id, "no version is recorded")
				assert.ElementsMatch(t, before, e.keys(t, v.prefix+"/uploads/"+id), "nothing is uploaded or deleted")
				// #1795 review round 2: upload --resume refused a deleted parent
				// sooner, as a --prev-manifest missing from the destination
				// (#1087). Every resume's checks come first now.
				var changed *parentChangedError
				assert.True(t, errors.As(err, &changed), "%v", err)
				assert.Equal(t, ExitError, ExitCode(err), "%v", err)
				assert.ErrorContains(t, err, v.parent)
				assertResumeWording(t, err, id)
				_, serr := resume.LoadState(id)
				assert.NoError(t, serr, "#1795 review round 2: a refusal before anything is written keeps the local state")
			})
		}
	}
}

// TestResume_ACompletedUploadWhoseStateWasKept pins #1625's third review
// round, its fourth finding: a resume checked the version an upload builds on
// and its version number before it found that the upload had completed. A
// complete upload whose resume state was kept (the run stopped after its
// manifest was stored) was refused once a later version took a number after
// its own, or once a prune rewrote the version it builds on, and told to
// delete what it stored: `cargoship delete` then removed a complete version.
// It is found already completed now, before those checks, and nothing is
// deleted. Since #1786 review round 2 the resume says so and succeeds.
func TestResume_ACompletedUploadWhoseStateWasKept(t *testing.T) {
	cmds := []struct {
		name   string
		resume func(t *testing.T, e *uploadEmulator, v twoVersions, prev, id string) (string, error)
	}{
		{"cargoship resume", func(t *testing.T, _ *uploadEmulator, _ twoVersions, _, id string) (string, error) {
			return runResumeCmd(t, id)
		}},
		{"upload --resume", func(t *testing.T, e *uploadEmulator, v twoVersions, prev, _ string) (string, error) {
			return e.upload(t, v.src, v.prefix, "--resume", "--incremental", "--prev-manifest", prev, "--direct-upload=false")
		}},
	}
	changes := []parentChange{
		{"a later version", func(t *testing.T, e *uploadEmulator, prefix, id string) func() error {
			return func() error {
				ctx := context.Background()
				m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
				if err != nil {
					return err
				}
				m.UploadID = fmt.Sprintf("20261206-%016x", time.Now().UnixNano())
				m.VersionOrdinal, m.PreviousManifestID = m.VersionOrdinal+1, id
				return m.UploadToS3(ctx, e.s3, true)
			}
		}},
		parentChanges[2], // a prune rewrote the version it builds on
	}
	for _, cmd := range cmds {
		for i, c := range changes {
			t.Run(cmd.name+"/"+c.name, func(t *testing.T) {
				e := newUploadEmulator(t)
				v := newTwoVersions(t, e, fmt.Sprintf("resume-parent-1625-done-%s-%d", strings.Fields(cmd.name)[1], i))
				rewriteVersion(t, v.src, "v3")
				prev := e.prevManifestFile(t, v.prefix, v.parent)
				id := e.interruptedUploadCmd(t, v.src, v.prefix, "--incremental", "--prev-manifest", prev, "--direct-upload=false")
				state, err := resume.LoadState(id)
				require.NoError(t, err)
				snap, err := resume.LoadParentSnapshot(id)
				require.NoError(t, err)
				require.NotNil(t, snap, "the upload saved the version it builds on as it started")
				out, err := runResumeCmd(t, id)
				require.NoError(t, err, out)
				// As a run that stopped once its manifest was stored leaves it.
				require.NoError(t, resume.SaveState(state))
				require.NoError(t, resume.SaveParentSnapshot(id, snap))
				target := id
				if i == 1 {
					target = v.parent
				}
				require.NoError(t, c.act(t, e, v.prefix, target)())
				before := e.keys(t, v.prefix)

				out, err = cmd.resume(t, e, v, prev, id)
				require.NoError(t, err, out)
				assert.Contains(t, out, "already completed — nothing to resume")
				assert.NotContains(t, out, "cargoship delete", "a complete version isn't to be deleted")
				assert.Contains(t, versionsUnder(t, e, v.prefix), id)
				assert.ElementsMatch(t, before, e.keys(t, v.prefix), "nothing is uploaded or deleted")
				assert.True(t, resume.StateExists(id), "the state is kept, marked completed")
			})
		}
	}
}
