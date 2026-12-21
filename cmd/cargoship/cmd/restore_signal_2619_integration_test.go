//go:build integration

package cmd

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// signalOnDemand2619 swaps the commands' signal handler for one the test
// delivers sig to when it chooses. deliver reports whether a handler was
// listening: a command that catches no signals never installs one.
func signalOnDemand2619(t *testing.T) (deliver func(sig os.Signal) bool) {
	t.Helper()
	prev := signalHandler
	t.Cleanup(func() { signalHandler = prev })
	var installed atomic.Pointer[chan os.Signal]
	signalHandler = func(parent context.Context) (context.Context, func() os.Signal, func()) {
		ch := make(chan os.Signal, 1)
		installed.Store(&ch)
		return cancelOnSignals(parent, ch, func() {})
	}
	return func(sig os.Signal) bool {
		ch := installed.Load()
		if ch == nil {
			return false
		}
		select {
		case *ch <- sig:
		default:
		}
		return true
	}
}

// answeredCtx2646 is a context whose Err is context.Canceled once cancelled
// is set, though its Done never closes: a request already answered when the
// signal lands completes, as one S3 answered just before it does, and its
// failure is recorded with the context cancelled.
type answeredCtx2646 struct {
	context.Context
	cancelled *atomic.Bool
}

func (c answeredCtx2646) Err() error {
	if c.cancelled.Load() {
		return context.Canceled
	}
	return c.Context.Err()
}

// signalAsAnswered2646 swaps the commands' signal handler for one whose
// signal, sig, lands when answered is called: from then the run's context
// reads as cancelled (answeredCtx2646), and sig as caught.
func signalAsAnswered2646(t *testing.T, sig os.Signal) (answered func()) {
	t.Helper()
	prev := signalHandler
	t.Cleanup(func() { signalHandler = prev })
	var cancelled atomic.Bool
	signalHandler = func(parent context.Context) (context.Context, func() os.Signal, func()) {
		return answeredCtx2646{Context: parent, cancelled: &cancelled}, func() os.Signal {
			if cancelled.Load() {
				return sig
			}
			return nil
		}, func() {}
	}
	return func() { cancelled.Store(true) }
}

// heldReads2619 points the commands at a proxy in front of the emulator that
// hands each GET of one of keys, objects in bucket, to read, and forwards
// everything else.
func heldReads2619(t *testing.T, bucket string, keys map[string]bool, read func(w http.ResponseWriter, r *http.Request,
	forward http.Handler)) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	rp := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for k := range keys {
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+bucket+"/"+k) {
				read(w, r, rp)
				return
			}
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	useEndpoint(t, srv.URL)
}

// leftIn2619 is what is in dir: the restore temporary files and the
// regular files, by their paths under dir.
func leftIn2619(t *testing.T, dir string) (temps, files []string) {
	t.Helper()
	require.NoError(t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, rerr := filepath.Rel(dir, p)
		require.NoError(t, rerr)
		if strings.HasPrefix(d.Name(), ".cargoship-restore-") {
			temps = append(temps, rel)
		} else {
			files = append(files, rel)
		}
		return nil
	}))
	return temps, files
}

// TestReaders_StopOnASignal pins #2619. Neither restore nor download caught
// SIGINT or SIGTERM, so a Ctrl-C killed the process as it wrote a file, and
// that file's temporary file, .cargoship-restore-<hex>.tmp, was left at the
// destination, full size or part-written. Nothing removed it, a rerun with
// --skip-existing said nothing of it, and a later sync of the destination
// stored it. Each catches both now, as upload does: the signal cancels the
// run, which removes the temporary files of the files it was writing, and the
// command exits 130 or 143. A restore names the temporary files already in
// the directories it writes to, as a stopped run of an earlier release left
// them, and leaves them as they are.
func TestReaders_StopOnASignal(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "readers-signal-2619"
	src := writeSourceTree(t, map[string]string{
		"a.txt":   strings.Repeat("cargoship-test 2619 a|", 512),
		"d/b.txt": strings.Repeat("cargoship-test 2619 b|", 512),
	})
	out, err := runOut(t, NewUploadCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion, "--ignore-budget")
	require.NoError(t, err, out)
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	m := ms[0]
	s3URL := "s3://" + e.bucket + "/" + prefix + "/uploads/" + m.UploadID
	data := map[string]bool{}
	for _, f := range m.Files {
		data[f.S3Key] = true
	}

	// The signal comes as the run reads its data: the read waits for it to
	// end the run.
	stopReading := func(t *testing.T, sig os.Signal) {
		t.Helper()
		deliver := signalOnDemand2619(t)
		heldReads2619(t, e.bucket, data, func(w http.ResponseWriter, r *http.Request, forward http.Handler) {
			if !deliver(sig) {
				forward.ServeHTTP(w, r) // nothing caught it: the read goes on
				return
			}
			select {
			case <-r.Context().Done():
			case <-time.After(30 * time.Second):
				t.Errorf("the read of %s went on after %v", r.URL.Path, sig)
			}
		})
	}

	readers := []struct {
		name, verb, done string
		sig              os.Signal
		code             int
		run              func(t *testing.T, dest string) (string, error)
	}{
		{"restore", "restore", "restored", syscall.SIGINT, ExitInterrupted, func(t *testing.T, dest string) (string, error) {
			return runOut(t, NewRestoreCmd(), s3URL, dest, "--region", testRegion, "--all")
		}},
		{"download", "download", "downloaded", syscall.SIGTERM, ExitTerminated, func(t *testing.T, dest string) (string, error) {
			return runOut(t, NewDownloadCmd(), s3URL, dest, "--region", testRegion)
		}},
	}
	for _, rd := range readers {
		t.Run(rd.name+" stopped as it reads", func(t *testing.T) {
			stopReading(t, rd.sig)
			dest := t.TempDir()

			out, err := rd.run(t, dest)
			require.Error(t, err, out)
			assert.Equal(t, rd.code, ExitCode(err), "%v\n%s", err, out)
			assert.ErrorContains(t, err, rd.verb+" interrupted by "+signalName(rd.sig)+" before it "+rd.done+" a file to "+dest+",")
			assert.ErrorContains(t, err, "context canceled", "the run's own error is kept")
			temps, files := leftIn2619(t, dest)
			assert.Empty(t, temps, "no temporary file is left")
			assert.Empty(t, files, "nothing was restored: its read was held")
		})
	}

	// One that lands as the handler is stopped, once every file is written,
	// doesn't undo the restore, and is said.
	t.Run("restore signalled once it is done", func(t *testing.T) {
		signalAtStop(t, os.Interrupt)
		dest := t.TempDir()

		out, err := runOut(t, NewRestoreCmd(), s3URL, dest, "--region", testRegion, "--all")
		require.NoError(t, err, out)
		assert.Contains(t, out, "SIGINT arrived as the restore finished")
		temps, files := leftIn2619(t, dest)
		assert.Empty(t, temps)
		assert.Len(t, files, 2, "both files are restored")
	})

	// One taken as the restore fails on its own, whose context it never
	// cancelled, is said, and the failure is the restore's error, exit 1.
	t.Run("restore failing on its own as a signal comes", func(t *testing.T) {
		take := signalTaken(t, os.Interrupt)
		heldReads2619(t, e.bucket, data, func(w http.ResponseWriter, _ *http.Request, _ http.Handler) {
			take()
			refused(w)
		})
		dest := t.TempDir()

		out, err := runOut(t, NewRestoreCmd(), s3URL, dest, "--region", testRegion, "--all")
		require.Error(t, err, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v\n%s", err, out)
		assert.NotContains(t, err.Error(), "interrupted")
		assert.Contains(t, out, "SIGINT arrived as the restore failed on its own")
	})

	// The #2646 review's fourth round, item 2: S3's 403, answered as the
	// signal cancels the run, and recorded once it has, is the restore's own
	// failure: it exits 1 with the 403. Any failure recorded once the
	// context was cancelled counted as the signal's, so it exited 130, to be
	// run again with --skip-existing, the 403 only in the cause.
	t.Run("restore refused by S3 as a signal comes", func(t *testing.T) {
		answered := signalAsAnswered2646(t, os.Interrupt)
		heldReads2619(t, e.bucket, data, func(w http.ResponseWriter, _ *http.Request, _ http.Handler) {
			answered()
			refused(w)
		})
		dest := t.TempDir()

		out, err := runOut(t, NewRestoreCmd(), s3URL, dest, "--region", testRegion, "--all")
		require.Error(t, err, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v\n%s", err, out)
		assert.NotContains(t, err.Error(), "interrupted")
		assert.ErrorContains(t, err, "AccessDenied", "the 403 is the restore's error")
		assert.Contains(t, out, "SIGINT arrived as the restore failed on its own")
		temps, _ := leftIn2619(t, dest)
		assert.Empty(t, temps)
	})

	// The #2646 review's fifth round, item 3: a direct object's body that the
	// cancellation ends cleanly, short, with no length declared, as HTTP/1
	// through a proxy can, is the signal's: it ended short of the size the
	// manifest records for its file. It failed as an integrity failure, a
	// checksum mismatch, so the restore exited 1 for a Ctrl-C.
	t.Run("restore whose objects are cut cleanly as a signal comes", func(t *testing.T) {
		require.Empty(t, m.Chunks, "the upload stores each file as its own object")
		answered := signalAsAnswered2646(t, os.Interrupt)
		heldReads2619(t, e.bucket, data, func(w http.ResponseWriter, r *http.Request, forward http.Handler) {
			answered()
			forward.ServeHTTP(&cleanCut2646{ResponseWriter: w, at: 256}, r)
		})
		dest := t.TempDir()

		out, err := runOut(t, NewRestoreCmd(), s3URL, dest, "--region", testRegion, "--all")
		require.Error(t, err, out)
		assert.Equal(t, ExitInterrupted, ExitCode(err), "%v\n%s", err, out)
		assert.ErrorContains(t, err, "restore interrupted by SIGINT")
		temps, files := leftIn2619(t, dest)
		assert.Empty(t, temps, "no temporary file is left")
		assert.Empty(t, files, "nothing was restored: each read was cut")
	})

	// A temporary file a stopped run left, in a directory the restore writes
	// to, is named, and left as it is: a restore running there now may be
	// writing it.
	t.Run("a temporary file a stopped run left is named", func(t *testing.T) {
		dest := t.TempDir()
		out, err := runOut(t, NewRestoreCmd(), s3URL, dest, "--region", testRegion, "--all")
		require.NoError(t, err, out)
		_, files := leftIn2619(t, dest)
		require.NotEmpty(t, files)
		dir := filepath.Dir(filepath.Join(dest, files[0]))
		stale := filepath.Join(dir, ".cargoship-restore-0123456789abcdef01234567.tmp")
		require.NoError(t, os.WriteFile(stale, []byte("cargoship-test 2619: a stopped restore's bytes"), 0o600))

		out, err = runOut(t, NewRestoreCmd(), s3URL, dest, "--region", testRegion, "--all", "--skip-existing")
		require.NoError(t, err, out)
		assert.Contains(t, out, fmt.Sprintf("%q", stale), "the rerun names it")
		assert.FileExists(t, stale, "and leaves it")
	})
}

// cleanCut2646 passes the first at bytes of a response's body through, with
// no length declared, flushed, so the server sends no length of its own, and
// drops the rest, so the body ends cleanly, short.
type cleanCut2646 struct {
	http.ResponseWriter
	at, n int
}

func (c *cleanCut2646) WriteHeader(code int) {
	c.Header().Del("Content-Length")
	c.ResponseWriter.WriteHeader(code)
}

func (c *cleanCut2646) Write(p []byte) (int, error) {
	if c.n >= c.at {
		return len(p), nil
	}
	n, err := c.ResponseWriter.Write(p[:min(len(p), c.at-c.n)])
	c.n += n
	if err != nil {
		return n, err
	}
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
	return len(p), nil
}

// errCut2646 is what the proxy's write of a body fails with once it has cut
// it (cutWriter2646).
var errCut2646 = errors.New("cargoship-test 2646: the body is cut")

// cutWriter2646 passes the first at bytes of a response through, flushed,
// then calls cut, and refuses the rest.
type cutWriter2646 struct {
	http.ResponseWriter
	at, n int
	cut   func()
}

func (c *cutWriter2646) Write(p []byte) (int, error) {
	if c.n >= c.at {
		return 0, errCut2646
	}
	k := min(len(p), c.at-c.n)
	n, err := c.ResponseWriter.Write(p[:k])
	c.n += n
	if err != nil || c.n < c.at {
		return n, err
	}
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
	c.cut()
	if n < len(p) {
		return n, errCut2646
	}
	return n, nil
}

// TestReaders_StopAsTheBodyStreams pins the #2646 review's second round,
// item 5, in a run: the signal comes as a large chunk's body streams in, not
// before its headers, and the run stops with exit 130 or 143, keeping no
// temporary file. A body cut so can fail with an error that isn't
// context.Canceled (io.ErrUnexpectedEOF, "http2: response body closed", a
// decoder's or tar's), and such a file wasn't counted as the signal's, so
// the run exited 1, saying it failed on its own.
func TestReaders_StopAsTheBodyStreams(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "readers-streaming-2646"
	big := make([]byte, 6<<20)
	_, err := rand.Read(big) // incompressible, so the chunk is large too
	require.NoError(t, err)
	src := writeSourceTree(t, map[string]string{
		"big.bin":   "cargoship-test 2646 big|" + string(big),
		"small.txt": strings.Repeat("cargoship-test 2646 small|", 64),
	})
	out, err := runOut(t, NewUploadCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion, "--ignore-budget")
	require.NoError(t, err, out)
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	m := ms[0]
	s3URL := "s3://" + e.bucket + "/" + prefix + "/uploads/" + m.UploadID
	data := map[string]bool{}
	for _, f := range m.Files {
		data[f.S3Key] = true
	}

	readers := []struct {
		name, verb string
		sig        os.Signal
		code       int
		run        func(t *testing.T, dest string) (string, error)
	}{
		{"restore", "restore", syscall.SIGINT, ExitInterrupted, func(t *testing.T, dest string) (string, error) {
			return runOut(t, NewRestoreCmd(), s3URL, dest, "--region", testRegion, "--all")
		}},
		{"download", "download", syscall.SIGTERM, ExitTerminated, func(t *testing.T, dest string) (string, error) {
			return runOut(t, NewDownloadCmd(), s3URL, dest, "--region", testRegion)
		}},
	}
	for _, rd := range readers {
		t.Run(rd.name, func(t *testing.T) {
			deliver := signalOnDemand2619(t)
			var cuts atomic.Int32
			heldReads2619(t, e.bucket, data, func(w http.ResponseWriter, r *http.Request, forward http.Handler) {
				forward.ServeHTTP(&cutWriter2646{ResponseWriter: w, at: 1 << 20, cut: func() {
					cuts.Add(1)
					if !deliver(rd.sig) {
						return
					}
					select {
					case <-r.Context().Done():
					case <-time.After(30 * time.Second):
						t.Errorf("the read of %s went on after %v", r.URL.Path, rd.sig)
					}
				}}, r)
			})
			dest := t.TempDir()

			out, err := rd.run(t, dest)
			require.Error(t, err, out)
			require.NotZero(t, cuts.Load(), "a body was cut as it streamed")
			assert.Equal(t, rd.code, ExitCode(err), "%v\n%s", err, out)
			assert.ErrorContains(t, err, rd.verb+" interrupted by "+signalName(rd.sig))
			temps, _ := leftIn2619(t, dest)
			assert.Empty(t, temps, "no temporary file is left")
		})
	}
}
