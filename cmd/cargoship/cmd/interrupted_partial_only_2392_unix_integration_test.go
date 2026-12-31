//go:build integration && unix

package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestInterrupted_APartialManifestWithNoLocalState_2392 pins #2392's review,
// item 1: a run whose local resume state couldn't be saved, but whose partial
// manifest was, was told "--resume can't continue it" and to `cargoship
// delete` what it stored, though `create upload --resume` continues from the
// partial manifest alone (findCreateResume). create upload's stop names that
// command now, and upload's, whose own --resume needs the local state, says
// create upload --resume can finish it. Each such resume completes it.
//
// #3155 review, round 8: a run that can't take its upload's lock, as with a
// state directory that is a file, is refused before it stores anything. So
// the directory breaks once the run holds the lock, as it stops
// (breakStateDir2392).
func TestInterrupted_APartialManifestWithNoLocalState_2392(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(e *uploadEmulator, t *testing.T, src, prefix string) (string, error)
		want func(id, src string) []string
	}{
		{"create upload", func(e *uploadEmulator, t *testing.T, src, prefix string) (string, error) {
			return e.createUpload(t, src, "--prefix", prefix)
		}, func(id, src string) []string {
			return []string{"upload " + id + " interrupted by SIGTERM: the chunks stored so far and its partial manifest " +
				"are kept, but its local resume state isn't; run `cargoship create upload --resume " + shellarg.Quote(src) + "` with the " +
				"same --bucket and --prefix to continue it"}
		}},
		{"upload", func(e *uploadEmulator, t *testing.T, src, prefix string) (string, error) {
			return e.upload(t, src, prefix)
		}, func(id, _ string) []string {
			return []string{"upload " + id + " interrupted by SIGTERM: what it stored so far and its partial manifest are " +
				"kept, but no local resume state was saved, so upload --resume can't continue it",
				"`cargoship create upload --resume` of the same source and destination can finish it from its partial manifest",
				"`cargoship delete` upload " + id}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := interruptedSource(t)
			const prefix = "interrupted-partial-only-2392"
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			dir, err := resume.GetStateDir()
			require.NoError(t, err)
			keep := make(chan os.Signal, 1)
			signal.Notify(keep, syscall.SIGTERM)
			defer signal.Stop(keep)
			h := holdChunks(t)
			useEndpoint(t, h.url)

			s := e.stopCreate(t, h, prefix, func() (string, error) { return tc.run(e, t, src, prefix) }, func() {
				breakStateDir2392(t, dir) // no local state can be saved as it stops
				require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGTERM))
			})
			require.Error(t, s.err, s.out)
			assert.Equal(t, ExitTerminated, ExitCode(s.err), "%v", s.err)
			var stopped *InterruptedError
			require.True(t, errors.As(s.err, &stopped), "%v", s.err)
			assert.Equal(t, s.id, stopped.UploadID)
			for _, w := range tc.want(s.id, src) {
				assert.ErrorContains(t, s.err, w)
			}
			_, perr := manifest.DownloadPartialManifestFromS3(context.Background(), e.s3, e.bucket, prefix, s.id)
			require.NoError(t, perr, "the partial manifest is stored")

			// The resume the error names completes it, from the partial manifest.
			require.NoError(t, os.Remove(dir))
			useEndpoint(t, substrateURL)
			out, err := e.createUpload(t, src, "--prefix", prefix, "--resume")
			require.NoError(t, err, out)
			m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, s.id)
			require.NoError(t, err, "upload %s is complete: %s", s.id, out)
			assert.Len(t, m.Files, interruptedFiles)
		})
	}
}

// breakStateDir2392 moves the state directory, dir, aside, with the lock
// file the run holds and any state it saved, and puts a file in its place,
// so the run's local state can't be saved there (#3155 review, round 8). A
// save that makes the directory again in between is moved aside too.
func breakStateDir2392(t *testing.T, dir string) {
	t.Helper()
	for i := 0; ; i++ {
		require.Less(t, i, 5, "the state directory couldn't be replaced with a file")
		require.NoError(t, os.Rename(dir, fmt.Sprintf("%s.aside-%d", dir, i)))
		if err := os.WriteFile(dir, []byte("not a directory"), 0o600); err == nil {
			return
		}
	}
}
