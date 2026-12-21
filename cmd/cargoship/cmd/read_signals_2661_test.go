package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// errNoHandler2661 is what a read gives when no signal handler was listening
// for the signal it was to deliver: the command catches no signals.
var errNoHandler2661 = errors.New("cargoship-test 2661: no signal handler was listening")

// signalOnRead2661 swaps the commands' signal handler for one the test
// delivers sig to when it chooses, and returns how: deliver reports whether
// a handler was listening.
func signalOnRead2661(t *testing.T, sig os.Signal) (deliver func() bool) {
	t.Helper()
	prev := signalHandler
	t.Cleanup(func() { signalHandler = prev })
	var installed atomic.Pointer[chan os.Signal]
	signalHandler = func(parent context.Context) (context.Context, func() os.Signal, func()) {
		ch := make(chan os.Signal, 1)
		installed.Store(&ch)
		return cancelOnSignals(parent, ch, func() {})
	}
	return func() bool {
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

// heldRead2661 is an S3 client whose every read delivers the signal, then
// waits for its context to end, as a read the signal stops does.
type heldRead2661 struct{ deliver func() bool }

func (h *heldRead2661) GetObject(ctx context.Context, _ *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if !h.deliver() {
		return nil, errNoHandler2661
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(30 * time.Second):
		return nil, errors.New("cargoship-test 2661: the read went on after the signal")
	}
}

// TestShell_ASignalStopsTheGetAndEndsTheShell pins #2661 for the shell's
// get without the emulator. The shell caught no signal, so a Ctrl-C killed
// it as a get wrote its file, and left the file's temporary file at the
// destination. The signal stops the get now, which removes its temporary
// file, and the shell ends there, exiting 130, saying how to finish.
func TestShell_ASignalStopsTheGetAndEndsTheShell(t *testing.T) {
	// The shell splits a line on white space, so get's destination is
	// relative: a temp directory's path can hold a space.
	t.Chdir(t.TempDir())
	deliver := signalOnRead2661(t, syscall.SIGINT)
	sh, out := newTestShell(t, "get README.md restored\nls\n")
	sh.se = manifest.NewSelectiveExtractor(buildShellManifest(), &heldRead2661{deliver: deliver}, 0)

	err := sh.run(context.Background())
	require.Error(t, err, out.String())
	assert.Equal(t, ExitInterrupted, ExitCode(err), "%v\n%s", err, out)
	assert.ErrorContains(t, err, "get interrupted by SIGINT before it restored a file to restored,")
	assert.ErrorContains(t, err, "; open the shell again and run the same get: ")
	assert.ErrorContains(t, err, "get: README.md: failed to restore: ", "the get's own error is kept")
	assert.Equal(t, 1, strings.Count(out.String(), "archive:/> "), "the shell ends at the get: %s", out)
	var left []string
	_ = filepath.WalkDir("restored", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			left = append(left, p)
		}
		return nil
	})
	assert.Empty(t, left, "no temporary file, nor any file, is left")
}

// TestShell_AGetWithoutASignalLeavesTheShellRunning: a get that fails on its
// own, with no signal, is said, and the shell goes on to its next command.
func TestShell_AGetWithoutASignalLeavesTheShellRunning(t *testing.T) {
	t.Chdir(t.TempDir())
	sh, out := newTestShell(t, "get README.md restored\npwd\n")
	require.NoError(t, sh.run(context.Background()))
	assert.Contains(t, out.String(), "get: README.md: failed to restore")
	assert.Equal(t, 3, strings.Count(out.String(), "archive:/> "), "the shell goes on: %s", out)
}

// TestAgainUnder_SaysHowToFinish pins the way on that a stopped read's error
// names (#2661): with --skip-existing unless the run had it, or
// --overwrite, which writes the files again, for restore and download as
// since #2619, and for browse, whose files are selected again.
func TestAgainUnder_SaysHowToFinish(t *testing.T) {
	const run, browse, selected = "run the same command again", "run the same browse command again", " and select the files again"
	for _, tc := range []struct {
		name           string
		existing       existingFileFlags
		restore, again string
	}{
		{"neither", existingFileFlags{},
			run + " with --skip-existing, which keeps them, to restore the rest",
			browse + " with --skip-existing, which keeps them," + selected + " to restore the rest"},
		{"--skip-existing", existingFileFlags{skip: true},
			run + " to restore the rest",
			browse + selected + " to restore the rest"},
		{"--overwrite", existingFileFlags{overwrite: true},
			run + ", which writes them all again",
			browse + selected + ", which writes them all again"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &readSignals{verb: "restore"}
			s.at("/dest", &tc.existing)
			assert.Equal(t, tc.restore, s.again, "restore's, as it was")
			assert.Equal(t, tc.again, againUnder(&tc.existing, browse, selected, "restore the rest"))
		})
	}
}

// TestReadInterruptedError_SaysTheRerun: a stopped read that kept no file
// names the command's own way to run it again, and "the same command" when
// it has none.
func TestReadInterruptedError_SaysTheRerun(t *testing.T) {
	sigint := &InterruptedError{Signal: syscall.SIGINT}
	for _, tc := range []struct {
		name, rerun, want string
		stats             *manifest.RestoreStats
	}{
		{"before the read", "", "; run the same command again: ", nil},
		{"before the read, its own", "the job stays ready: run the same command again",
			"; the job stays ready: run the same command again: ", nil},
		{"none restored, its own", "open the shell again and run the same get",
			"; open the shell again and run the same get: ", &manifest.RestoreStats{Failed: 1, Canceled: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &readSignals{verb: "get", done: "restored", stats: tc.stats}
			s.finishBy("dest", "unused", tc.rerun)
			err := &readInterruptedError{InterruptedError: sigint, signals: s, cause: context.Canceled}
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// tempRoot2661 points the system's temporary directory at a new one of the
// test's, and returns it.
func tempRoot2661(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, v := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(v, dir)
	}
	return dir
}

// scratchIn2661 is the temporary directories a cat or a head, verb, made in
// dir.
func scratchIn2661(t *testing.T, dir, verb string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, "cargoship-"+verb+"-*"))
	require.NoError(t, err)
	return matches
}

// TestShell_ASignalStopsTheReadOfACatOrAHead pins #2661 for the shell's cat
// and head. Neither caught a signal, so a Ctrl-C killed the shell as it read
// the file into a temporary directory, cargoship-cat-* or cargoship-head-*,
// which was left in the system's temporary directory. The signal stops the
// read now, the directory is removed, and the shell ends there, exiting 130,
// as a get does.
func TestShell_ASignalStopsTheReadOfACatOrAHead(t *testing.T) {
	for _, verb := range []string{"cat", "head"} {
		t.Run(verb, func(t *testing.T) {
			tmp := tempRoot2661(t)
			deliver := signalOnRead2661(t, syscall.SIGINT)
			sh, out := newTestShell(t, verb+" README.md\nls\n")
			sh.se = manifest.NewSelectiveExtractor(buildShellManifest(), &heldRead2661{deliver: deliver}, 0)

			err := sh.run(context.Background())
			require.Error(t, err, out.String())
			assert.Equal(t, ExitInterrupted, ExitCode(err), "%v\n%s", err, out)
			assert.ErrorContains(t, err, verb+" interrupted by SIGINT, and the temporary directory it read the file "+
				"into is removed; open the shell again and run the same "+verb+": ")
			assert.ErrorContains(t, err, verb+": README.md: failed to restore: ", "its own error is kept")
			assert.Equal(t, 1, strings.Count(out.String(), "archive:/> "), "the shell ends there: %s", out)
			assert.Empty(t, scratchIn2661(t, tmp, verb), "its temporary directory is removed")
		})
	}
}

// signalNow2661 swaps the commands' signal handler for one whose signal,
// sig, the test lands with deliver, which has cancelled the run's context
// when it returns. deliver does nothing when no handler was installed.
func signalNow2661(t *testing.T, sig os.Signal) (deliver func()) {
	t.Helper()
	prev := signalHandler
	t.Cleanup(func() { signalHandler = prev })
	var cancel atomic.Pointer[context.CancelFunc]
	var landed atomic.Bool
	signalHandler = func(parent context.Context) (context.Context, func() os.Signal, func()) {
		ctx, c := context.WithCancel(parent)
		cancel.Store(&c)
		return ctx, func() os.Signal {
			if landed.Load() {
				return sig
			}
			return nil
		}, func() {}
	}
	return func() {
		if c := cancel.Load(); c != nil {
			landed.Store(true)
			(*c)()
		}
	}
}

// servesFile2661 is an S3 client that answers every read with body.
type servesFile2661 struct{ body []byte }

func (s *servesFile2661) GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(s.body)), ContentLength: aws.Int64(int64(len(s.body)))}, nil
}

// signalOnOutput2661 is a shell's output that lands the signal as marker is
// written to it. It is an io.Writer alone, so a copy to it writes.
type signalOnOutput2661 struct {
	buf     bytes.Buffer
	marker  []byte
	deliver func()
}

func (w *signalOnOutput2661) Write(p []byte) (int, error) {
	n, err := w.buf.Write(p)
	if bytes.Contains(p, w.marker) {
		w.deliver()
	}
	return n, err
}

func (w *signalOnOutput2661) String() string { return w.buf.String() }

// TestShell_ASignalStopsACatAsItWrites is the rest of #2661 for cat: a
// signal as cat writes the file out stops it there, as a Ctrl-C of a cat of
// a large file did, and the temporary directory the file was read into is
// removed. The shell ends, exiting 130.
func TestShell_ASignalStopsACatAsItWrites(t *testing.T) {
	tmp := tempRoot2661(t)
	deliver := signalNow2661(t, syscall.SIGINT)
	m := buildShellManifest()
	marker := []byte("cargoship-test 2661: the file's first bytes|")
	var readme []byte
	for i := range m.Files {
		if m.Files[i].Path == "README.md" {
			readme = append(bytes.Clone(marker), bytes.Repeat([]byte("x"), int(m.Files[i].Size)-len(marker))...)
		}
	}
	require.NotEmpty(t, readme)
	sh, _ := newTestShell(t, "cat README.md\nls\n")
	sh.se = manifest.NewSelectiveExtractor(m, &servesFile2661{body: readme}, 0)
	out := &signalOnOutput2661{marker: marker, deliver: deliver}
	sh.out = out

	err := sh.run(context.Background())
	require.Error(t, err, out.String())
	assert.Equal(t, ExitInterrupted, ExitCode(err), "%v\n%s", err, out)
	assert.ErrorContains(t, err, "cat interrupted by SIGINT, and the temporary directory it read the file into is removed")
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, strings.Count(out.String(), "archive:/> "), "the shell ends there: %s", out)
	assert.Empty(t, scratchIn2661(t, tmp, "cat"), "its temporary directory is removed")
}
