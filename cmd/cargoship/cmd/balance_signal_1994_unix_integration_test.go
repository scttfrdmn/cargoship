//go:build integration && unix

package cmd

import (
	"bytes"
	"context"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// signalBalance runs run, sends sig to this process once held receives, and
// returns what run printed and its error.
func signalBalance(t *testing.T, sig syscall.Signal, held <-chan struct{}, run func() (string, error)) (string, error) {
	t.Helper()
	// Without this, a signal that nothing else handles ends the test binary.
	keep := make(chan os.Signal, 1)
	signal.Notify(keep, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(keep)
	type ran struct {
		out string
		err error
	}
	done := make(chan ran, 1)
	go func() {
		out, err := run()
		done <- ran{out, err}
	}()
	select {
	case <-held:
	case r := <-done:
		t.Fatalf("the balance ended before its request was held: %v\n%s", r.err, r.out)
	case <-time.After(60 * time.Second):
		t.Fatal("the balance's request was never held")
	}
	require.NoError(t, syscall.Kill(syscall.Getpid(), sig))
	select {
	case <-keep:
	case <-time.After(10 * time.Second):
		t.Fatalf("%v never arrived", sig)
	}
	select {
	case r := <-done:
		return r.out, r.err
	case <-time.After(90 * time.Second):
		t.Fatal("the balance did not return once it was signalled")
	}
	return "", nil
}

// manifestETag is the ETag of the stored manifest of upload id at prefix.
func (e *uploadEmulator) manifestETag(t *testing.T, prefix, id string) string {
	t.Helper()
	head, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ))})
	require.NoError(t, err)
	return aws.ToString(head.ETag)
}

// isNewChunkPut picks the write of a chunk a balance stores.
func isNewChunkPut(r *http.Request) bool {
	return r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/chunk-rebalance-") &&
		r.Header.Get("X-Amz-Copy-Source") == ""
}

// TestBalanceExecute_StopsOnASignal pins #1994. balance --execute ran on
// context.Background() with no signal handling, so Ctrl-C, or the SIGTERM
// of systemd or Kubernetes, ended it at once as it wrote its new chunks:
// they were left, billed, named by nothing, though the docs said they are
// deleted. It now stops as upload does: it deletes the new chunks it wrote,
// leaves the manifest as it was, and exits 130 for SIGINT, 143 for SIGTERM.
func TestBalanceExecute_StopsOnASignal(t *testing.T) {
	for _, tc := range []struct {
		sig  syscall.Signal
		name string
		code int
	}{
		{syscall.SIGINT, "SIGINT", ExitInterrupted},
		{syscall.SIGTERM, "SIGTERM", ExitTerminated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix, id := balanceUpload(t, e, "signal-"+strings.ToLower(tc.name), 300, 16*1024, 8, "STANDARD")
			before, etag := e.keys(t, prefix), e.manifestETag(t, prefix, id)

			held := make(chan struct{}, 1)
			put := &raceStep{match: isNewChunkPut, serve: func(w http.ResponseWriter, r *http.Request, next http.Handler) {
				// Read whole, so the server sees the client close the
				// connection, and cancels r's context.
				body, err := io.ReadAll(r.Body)
				if err != nil {
					return
				}
				held <- struct{}{}
				select {
				case <-r.Context().Done(): // the signal stopped the write
				case <-time.After(20 * time.Second):
					r.Body = io.NopCloser(bytes.NewReader(body))
					next.ServeHTTP(w, r)
				}
			}}
			raceProxy(t, put)

			out, err := signalBalance(t, tc.sig, held, func() (string, error) {
				return e.balance(t, prefix, id, nil, "--execute", "--yes")
			})
			put.off.Store(true)
			require.Error(t, err, "a balance stopped by %s must say so: %s", tc.name, out)
			assert.Equal(t, tc.code, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, "balance of "+id+" interrupted by "+tc.name+" before its updated manifest "+
				"was stored, so the manifest is as it was")
			assert.ErrorContains(t, err, "the new chunks it wrote are deleted")
			assert.Equal(t, etag, e.manifestETag(t, prefix, id), "the manifest is as it was")
			assert.Equal(t, before, e.keys(t, prefix), "every new chunk is deleted, and nothing else")
		})
	}
}

// heldInput is a terminal's input that nobody answers: its first read says
// so on held, and returns only once release is closed.
type heldInput struct {
	held    chan struct{}
	release chan struct{}
}

func (in *heldInput) Read([]byte) (int, error) {
	in.held <- struct{}{}
	<-in.release
	return 0, io.EOF
}

// TestBalanceExecute_StopsOnASignalAtThePrompt pins #1994 at the question
// --execute asks before it writes anything. The handler is there from the
// start of the run, so a signal at the prompt stops it, not only one while it
// writes chunks: it exits 130, and nothing is written. Waiting on its
// answer, it took the signal and waited on.
func TestBalanceExecute_StopsOnASignalAtThePrompt(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, id := balanceUpload(t, e, "signal-prompt", 2, 16*1024, 4, "STANDARD_IA")
	before, etag := e.keys(t, prefix), e.manifestETag(t, prefix, id)
	in := &heldInput{held: make(chan struct{}, 1), release: make(chan struct{})}
	t.Cleanup(func() { close(in.release) })

	out, err := signalBalance(t, syscall.SIGINT, in.held, func() (string, error) {
		return e.balance(t, prefix, id, in, "--execute")
	})
	require.Error(t, err, out)
	assert.Contains(t, out, "Proceed with the rebalance? [y/N]: ")
	assert.Equal(t, ExitInterrupted, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "balance of "+id+" interrupted by SIGINT before it wrote anything, so the upload "+
		"is as it was")
	assert.Equal(t, etag, e.manifestETag(t, prefix, id))
	assert.Equal(t, before, e.keys(t, prefix), "nothing is written")
}

// TestBalanceExecute_ASignalOnceTheManifestIsStoredCompletes pins #1994's
// rule for a signal that lands once the updated manifest is stored, as the
// balance waits for the response to its write: the balance stands, so it
// finishes what follows (removing the chunks it vacated), says the signal
// came after the manifest was stored, and exits 0.
func TestBalanceExecute_ASignalOnceTheManifestIsStoredCompletes(t *testing.T) {
	e := newUploadEmulator(t)
	// Two files in one chunk, which the balance vacates.
	prefix, id := balanceUpload(t, e, "signal-stored", 2, 16*1024, 4, "STANDARD")
	held := make(chan struct{}, 1)
	write := &raceStep{match: func(r *http.Request) bool {
		return r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/uploads/"+id+"/"+manifest.ManifestFileNameGZ)
	}, serve: func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r) // S3 stores it
		held <- struct{}{}
		select {
		case <-r.Context().Done(): // the signal ended the write; the balance reads the manifest back
			return
		case <-time.After(20 * time.Second):
		}
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}}
	raceProxy(t, write)

	out, err := signalBalance(t, syscall.SIGINT, held, func() (string, error) {
		return e.balance(t, prefix, id, nil, "--execute", "--yes")
	})
	write.off.Store(true)
	require.NoError(t, err, "the manifest was stored before the signal: %s", out)
	assert.Contains(t, out, "⚠️  SIGINT arrived after the updated manifest of "+id+" was stored; the balance stands, "+
		"and this run finished what followed first")
	assert.Equal(t, 1, strings.Count(out, "arrived after"), "once: %s", out)
	assert.NotContains(t, out, "Interrupted once the updated manifest was stored", "said once")
	assert.Contains(t, out, "✅ Rebalancing complete!")
	assert.Contains(t, out, "🧹 Deleted 1 of 1 vacated chunk(s)", "what follows the store ran")
	e.requireChunksStored(t, prefix, id)
	assert.Empty(t, e.unnamedChunks(t, prefix, id), "the vacated chunks are deleted")
}

// TestBalanceExecute_ASignalOnceTheManifestIsStoredThenAFailureSaysSo pins
// #2038 item 2, how balance wires its late-signal warning: a signal once
// the updated manifest is stored, then a failure of what follows (the check
// for a pre-#1012 copy of the manifest, refused), exits 1, and the warning
// says to see above for what followed, not that this run finished it. Only
// lateSignalWarning itself was pinned, so a warning given no error, as if
// what followed had run to its end, passed every test.
func TestBalanceExecute_ASignalOnceTheManifestIsStoredThenAFailureSaysSo(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, id := balanceUpload(t, e, "signal-stored-then-fails", 2, 16*1024, 4, "STANDARD")
	held := make(chan struct{}, 1)
	write := &raceStep{match: func(r *http.Request) bool {
		return r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/uploads/"+id+"/"+manifest.ManifestFileNameGZ)
	}, serve: func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r) // S3 stores it
		held <- struct{}{}
		select {
		case <-r.Context().Done(): // the signal ended the write; the balance reads the manifest back
			return
		case <-time.After(20 * time.Second):
		}
		maps.Copy(w.Header(), rec.Header())
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}}
	// Only the removal of a pre-#1012 copy, once the manifest is stored,
	// asks for the legacy key with a HEAD.
	legacy := &raceStep{match: func(r *http.Request) bool {
		return r.Method == http.MethodHead && strings.HasSuffix(r.URL.Path, "//uploads/"+id+"/"+manifest.ManifestFileNameGZ)
	}, status: http.StatusForbidden}
	raceProxy(t, write, legacy)

	out, err := signalBalance(t, syscall.SIGINT, held, func() (string, error) {
		return e.balance(t, prefix, id, nil, "--execute", "--yes")
	})
	write.off.Store(true)
	legacy.off.Store(true)
	require.Error(t, err, "what followed the store failed: %s", out)
	assert.Equal(t, ExitError, ExitCode(err), "a failure, not an interruption: %v", err)
	assert.ErrorContains(t, err, "rebalanced, but a pre-#1012 manifest of "+id+" could not be removed")
	assert.True(t, legacy.fired.Load(), "the check for a pre-#1012 copy ran")
	assert.Contains(t, out, "left the 1 vacated chunk(s) in place", "what followed said what it did")
	assert.Contains(t, out, "⚠️  SIGINT arrived after the updated manifest of "+id+" was stored; the balance stands; "+
		"see above for what followed")
	assert.NotContains(t, out, "this run finished what followed first")
	assert.Equal(t, 1, strings.Count(out, "arrived after"), "once: %s", out)
	e.requireChunksStored(t, prefix, id)
}

// TestBalanceExecute_ASignalAsTheManifestIsWrittenKeepsTheChunks pins
// #1994 for a signal that stops the write of the updated manifest, which S3
// may still store: the new chunks are kept and named, as after any write
// that got no answer (#1791 review), and the run exits 130.
func TestBalanceExecute_ASignalAsTheManifestIsWrittenKeepsTheChunks(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, id := balanceUpload(t, e, "signal-writing", 2, 16*1024, 4, "STANDARD")
	etag := e.manifestETag(t, prefix, id)
	held := make(chan struct{}, 1)
	write := &raceStep{match: func(r *http.Request) bool {
		return r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/uploads/"+id+"/"+manifest.ManifestFileNameGZ)
	}, serve: func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		held <- struct{}{}
		select {
		case <-r.Context().Done(): // the signal ended the write, which isn't stored
		case <-time.After(20 * time.Second):
			r.Body = io.NopCloser(bytes.NewReader(body))
			next.ServeHTTP(w, r)
		}
	}}
	raceProxy(t, write)

	out, err := signalBalance(t, syscall.SIGINT, held, func() (string, error) {
		return e.balance(t, prefix, id, nil, "--execute", "--yes")
	})
	write.off.Store(true)
	require.Error(t, err, out)
	assert.Equal(t, ExitInterrupted, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "balance of "+id+" interrupted by SIGINT as it stored its updated manifest")
	assert.ErrorContains(t, err, "new chunk(s) the rebalance wrote are kept")
	assertKeptChunksWayOn(t, err) // #3160
	assert.Equal(t, etag, e.manifestETag(t, prefix, id), "the manifest is as it was")
	for _, k := range rebalanceChunks(e.keys(t, prefix)) {
		assert.ErrorContains(t, err, "s3://"+e.bucket+"/"+k, "each chunk kept is named")
	}
}
