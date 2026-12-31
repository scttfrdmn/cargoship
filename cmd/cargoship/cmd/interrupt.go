package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// interruptedRun reports whether a run that caught sig (nil if none) stopped
// for it: an interruption, which keeps what it stored for --resume. A signal
// that lands after the final manifest is written, before the handler is
// released, doesn't undo the upload. Reporting it as interrupted exited 130
// and told the user to --resume an upload that had completed, which the
// resume then refused.
//
// #2038 review, Low 1: nor does one that lands as a run that failed on its
// own ends. Every run that didn't succeed was taken as interrupted: it exited
// 130, said its resume state was kept and to --resume, though the failure's
// cleanup may have removed what it stored, and its own error went unsaid. A
// run stopped for the signal when the pipeline found its context cancelled
// (Result.Interrupted, which an unconfirmed final manifest sets too, with
// the context live), or, with no result, when it failed with the cancellation.
func interruptedRun(sig os.Signal, result *pipeline.Result, err error) bool {
	if result == nil {
		return stoppedBySignal(sig, err)
	}
	return sig != nil && result.Interrupted && unconfirmedManifest(result) == nil
}

// stoppedBySignal reports whether work that caught sig (nil if none), and
// failed with err, stopped for it: err is the cancellation sig made. Work
// that failed on its own as sig arrived didn't (#2038 review).
func stoppedBySignal(sig os.Signal, err error) bool {
	return sig != nil && errors.Is(err, context.Canceled)
}

// warnSignalOnFailure warns on w that sig arrived as what, a run, failed on
// its own (#2038 review). The command reports that failure, with its exit
// code, not an interruption, which says to resume what the failure may have
// removed.
func warnSignalOnFailure(w io.Writer, sig os.Signal, what string) {
	_, _ = fmt.Fprintf(w, "⚠️  %s arrived as %s failed on its own; its error is reported, not an interruption\n",
		signalName(sig), what)
}

// signalHold is a run's signal handler, whose caught and stop signalHandler
// returned, held past the run that didn't stop for a signal until what
// follows it records the run's cost (#2710). The handler was stopped as the
// run ended, so a signal between that and the record had its default
// handling, which ended the process, and the run's cost went unrecorded.
//
// #2754 review: a signal the held handler caught was then only said, and
// the run went on, as with --dvc-auto to store its manifest again, and
// exited 0, so a supervisor's SIGTERM no longer stopped it. The caller
// releases the handler once the cost is recorded, and a signal release
// returns stops the run there (warnStoppedAfterRecord).
type signalHold struct {
	caught func() os.Signal
	stop   func()
	// said is the signal the run's end said, as a run that failed on its own
	// says it (warnSignalOnFailure), nil if none; say says one for a return
	// before the record (end).
	said os.Signal
	say  func(os.Signal)
	once sync.Once
	late os.Signal // caught, not said, and not yet returned by release
}

// holdSignals holds the handler whose caught and stop signalHandler
// returned; said and say are signalHold's.
func holdSignals(caught func() os.Signal, stop func(), said os.Signal, say func(os.Signal)) *signalHold {
	return &signalHold{caught: caught, stop: stop, said: said, say: say}
}

// release stops the handler, the first time it is called, and returns the
// signal it caught that the run's end didn't say, nil if none, for the caller
// to say. A later call returns nil.
func (h *signalHold) release() os.Signal {
	h.once.Do(func() {
		h.stop()
		// caught reports the first signal only, so one said is the one
		// caught.
		if sig := h.caught(); sig != nil && h.said == nil {
			h.late = sig
		}
	})
	late := h.late
	h.late = nil
	return late
}

// end releases the handler for a return before the record, and says with say
// a signal release returns. A caller defers it.
func (h *signalHold) end() {
	if late := h.release(); late != nil {
		h.say(late)
	}
}

// runCompleted reports whether a run that ended with result and err stored
// its upload, which stands.
func runCompleted(result *pipeline.Result, err error) bool {
	return err == nil && result != nil && result.Success
}

// warnRunSignal warns on w of sig, which reached the run of upload id, ended
// with result and err, without stopping it (interruptedRun): after the upload
// completed, which stands, or as the run failed on its own.
func warnRunSignal(w io.Writer, sig os.Signal, id string, result *pipeline.Result, err error) {
	if runCompleted(result, err) {
		warnLateSignal(w, sig, id)
		return
	}
	warnSignalOnFailure(w, sig, "upload "+id)
}

// warnStoppedAfterRecord warns on w that sig, which the run of upload id
// caught without stopping it, arrived after the upload completed, which
// stands, and that the run stopped once the upload's cost record came to
// recorded, as a signal asks (#2754 review): without skipped, the steps it
// would have taken next, each named with the command that takes it later,
// where one does. It says nothing of --resume, which refuses an upload that
// is complete.
//
// #2754 review, round 3, 2: it said the cost was recorded whatever the
// record came to. An upload with no project, and no budget store, has none,
// and one that failed, as its warning says, recorded nothing.
func warnStoppedAfterRecord(w io.Writer, sig os.Signal, id string, recorded costOutcome, skipped []string) {
	_, _ = fmt.Fprintf(w, "⚠️  %s arrived after upload %s completed; %s. The run stopped there", signalName(sig), id,
		recorded.said())
	if len(skipped) == 0 {
		_, _ = fmt.Fprintln(w)
		return
	}
	_, _ = fmt.Fprintln(w, ", without:")
	for _, step := range skipped {
		_, _ = fmt.Fprintf(w, "   • %s\n", step)
	}
}

// InterruptedError reports an upload that SIGINT or SIGTERM stopped (#1244).
// The chunks it stored, its partial manifest and its local resume state are
// kept, so running the same command with --resume continues it.
type InterruptedError struct {
	Signal   os.Signal
	UploadID string
	// Unsaved is set when the run saved no local resume state (#2392), as
	// when the signal landed before its first write, as it checked that its
	// upload ID is unused; Started when the run reached its stages, and so
	// may have stored something. An upload error that leaves Unsaved unset
	// says to --resume.
	Unsaved, Started bool
	// Partial is set, with Unsaved, when the upload's partial manifest is
	// stored (pipeline.Result.PartialManifestStored), which `create upload
	// --resume` continues from with no local state (#2392 review). Dir is
	// the SOURCE_DIR of a create upload's run, "" for upload's.
	Partial bool
	Dir     string
	// Manifest is the s3:// URL of the final manifest whose write the
	// signal stopped, which S3 may yet store (manifestMayLandAt, #3182), ""
	// otherwise. That manifest names every object the run stored, so the
	// error says to delete none of them.
	Manifest string
}

// uploadInterrupted is the *InterruptedError of upload upload's run, which
// returned result, stopped by sig, and Dir its SOURCE_DIR for create
// upload's: Unsaved when it saved no resume state (#2392), Started once it
// reached its stages, Partial when its partial manifest is stored, and
// Manifest when the signal stopped its final manifest's write (#3182).
func uploadInterrupted(sig os.Signal, upload string, result *pipeline.Result, dir string) *InterruptedError {
	return &InterruptedError{Signal: sig, UploadID: upload, Unsaved: !resumableState(upload), Started: result != nil,
		Partial: result != nil && result.PartialManifestStored, Dir: dir, Manifest: manifestMayLandAt(result)}
}

// Error names the signal, what is kept, and how the upload continues. #2392:
// one that saved no resume state isn't called resumable, as #2314's review
// had sync's not be: --resume found no state to continue. Its review: one
// whose partial manifest is stored is, by `create upload --resume`, so the
// error names that, not only `cargoship delete`.
func (e *InterruptedError) Error() string {
	name := signalName(e.Signal)
	if e.Manifest != "" {
		return e.manifestMayLand(name)
	}
	switch {
	case e.Unsaved && !e.Started:
		return fmt.Sprintf("upload %s interrupted by %s before it stored anything: nothing is kept and no resume "+
			"state was saved, so running the same command again is all it takes", e.UploadID, name)
	case e.Unsaved && e.Partial && e.Dir != "":
		return fmt.Sprintf("upload %s interrupted by %s: the chunks stored so far and its partial manifest are kept, "+
			"but its local resume state isn't; run `cargoship create upload --resume %s` with the same --bucket and "+
			"--prefix to continue it, which finds the upload by its partial manifest", e.UploadID, name, shellArg(e.Dir))
	case e.Unsaved && e.Partial:
		return fmt.Sprintf("upload %s interrupted by %s: what it stored so far and its partial manifest are kept, but "+
			"no local resume state was saved, so upload --resume can't continue it. `cargoship create upload --resume` "+
			"of the same source and destination can finish it from its partial manifest. Running the same command "+
			"again instead uploads it as a new upload, and `cargoship delete` upload %s removes what this one stored",
			e.UploadID, name, e.UploadID)
	case e.Unsaved:
		return fmt.Sprintf("upload %s interrupted by %s: what it stored so far is kept, but no resume state was "+
			"saved, so --resume can't continue it. Running the same command again uploads it as a new upload, and "+
			"`cargoship delete` upload %s removes what this one stored", e.UploadID, name, e.UploadID)
	}
	return fmt.Sprintf("upload %s interrupted by %s: the chunks stored so far and the resume state are kept; "+
		"run the same command with --resume to continue it", e.UploadID, name)
}

// manifestMayLand is Error for a run that the signal named name stopped as
// it wrote its final manifest, which S3 may yet store at e.Manifest (#3182).
// That manifest names every object the run stored, so the way on deletes
// none of them: a resume writes it if it isn't stored, and says the upload
// completed if it is. The Unsaved cases said that `cargoship delete`
// removes what the upload stored, and a delete before the write landed
// removed what the manifest then names. With no resume state, nor partial
// manifest, to continue from, the way on waits until the write can't land
// (mayLandSettled).
func (e *InterruptedError) manifestMayLand(name string) string {
	head := fmt.Sprintf("upload %s interrupted by %s as it wrote its final manifest, which S3 may yet store at %s. "+
		"Nothing was deleted", e.UploadID, name, e.Manifest)
	switch {
	case e.Unsaved && e.Partial && e.Dir != "":
		return fmt.Sprintf("%s: the chunks stored so far and its partial manifest are kept, but its local resume "+
			"state isn't; run `cargoship create upload --resume %s` with the same --bucket and --prefix, which finds the "+
			"upload by its partial manifest: %s", head, shellArg(e.Dir), resumeFinishes)
	case e.Unsaved && e.Partial:
		return fmt.Sprintf("%s: what it stored so far and its partial manifest are kept, but no local resume state was "+
			"saved, so upload --resume can't continue it. `cargoship create upload --resume` of the same source and "+
			"destination finishes it from its partial manifest: %s", head, resumeFinishes)
	case e.Unsaved:
		return fmt.Sprintf("%s: what it stored so far is kept, but no resume state was saved, so --resume can't "+
			"continue it. %s", head, mayLandSettled(e.UploadID, e.Manifest, "running the same command again"))
	}
	return fmt.Sprintf("%s: the chunks stored so far and the resume state are kept; run the same command with --resume: %s",
		head, resumeFinishes)
}

// resumeFinishes is what a resume does of an upload whose final manifest S3
// may yet store (#3182), and why the upload mustn't be deleted.
const resumeFinishes = "it writes the manifest if it isn't stored, and if it is, says the upload already completed, " +
	"which it then is. Don't delete the upload: S3 may still store its manifest, which then names what the delete removed"

// mayLandSettled is the way on for upload upload, whose final manifest S3 may
// yet store at manifest, when nothing can resume it (#3182): again is what
// uploads it afresh. It waits until no request of the stopped run can still
// be stored, orphanQuietPeriod, as delete waits for an upload with no
// manifest, and then the manifest is there or never will be. Only then does
// it name the delete of what the upload stored.
func mayLandSettled(upload, manifest, again string) string {
	return fmt.Sprintf("Wait %s, until no request of the run can still be stored, then run `cargoship verify %s`: if it "+
		"finds the manifest, the upload is complete. If it finds none, %s uploads it as a new upload, and `cargoship "+
		"delete` of upload %s then removes what this one stored", waitOf(orphanQuietPeriod), uploadOf(manifest), again,
		upload)
}

// uploadOf is the s3://bucket/prefix/uploads/<id> URL of the upload whose
// manifest is at manifest, an s3:// URL.
func uploadOf(manifest string) string {
	if i := strings.LastIndex(manifest, "/"); i > len("s3://") {
		return manifest[:i]
	}
	return manifest
}

// ExitCode is 128 plus the signal number, the shell's convention for a
// process stopped by a signal: ExitInterrupted (130) for SIGINT and
// ExitTerminated (143) for SIGTERM.
func (e *InterruptedError) ExitCode() int {
	switch e.Signal {
	case syscall.SIGINT:
		return ExitInterrupted
	case syscall.SIGTERM:
		return ExitTerminated
	}
	if s, ok := e.Signal.(syscall.Signal); ok {
		return 128 + int(s)
	}
	return ExitError
}

func signalName(sig os.Signal) string {
	switch sig {
	case syscall.SIGINT:
		return "SIGINT"
	case syscall.SIGTERM:
		return "SIGTERM"
	}
	return sig.String()
}

// signalHandler is how upload, resume, create upload, balance (a dry run
// too, the #2641 review, round 7), sync and migrate (#2314) catch SIGINT and
// SIGTERM: cancelOnSignal, which a test swaps for a handler whose signal it
// delivers when it chooses (#2038 review).
var signalHandler = cancelOnSignal

// cancelOnSignal returns a context that SIGINT or SIGTERM cancels, a function
// that reports the signal that did (nil if none), and a stop function that
// releases the signals. After the first signal the default handling is back,
// so a second Ctrl-C ends the process at once if saving the resume state
// hangs. A signal delivered before stop is caught, though the handler hadn't
// taken it yet (#2038), so a caller that reads caught after stop misses none.
func cancelOnSignal(parent context.Context) (ctx context.Context, caught func() os.Signal, stop func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	return cancelOnSignals(parent, ch, func() { signal.Stop(ch) })
}

// stopSignal is the cause of a run's context that a stop signal, SIGINT or
// SIGTERM, cancelled, as context.Cause reports it (#2991): the budget
// gate's holds then bound their final writes from it (boundBudgetHolds),
// where a stop of the handler, the run done, cancels it without one. It
// reads as signal.NotifyContext's cause does, and is context.Canceled, as
// the context's own error is.
type stopSignal struct{ sig os.Signal }

// Error says which signal was received.
func (s *stopSignal) Error() string { return fmt.Sprintf("%v signal received", s.sig) }

// Unwrap is context.Canceled.
func (s *stopSignal) Unwrap() error { return context.Canceled }

// stopSignalOf is the stop signal that cancelled ctx, a context of
// cancelOnSignal's or notifyContext's or one of its children; nil while ctx
// is live, or when something else ended it.
func stopSignalOf(ctx context.Context) os.Signal {
	var s *stopSignal
	if errors.As(context.Cause(ctx), &s) {
		return s.sig
	}
	return nil
}

// notifyContext is signal.NotifyContext for SIGINT and SIGTERM, which
// `ghostship run` stops on, with the default handling back once ctx is done,
// as cancelOnSignal's is: a second signal ends the agent at once if its
// cycle's save hangs. NotifyContext kept both signals registered until stop,
// which RunE deferred, so every signal after the first was swallowed (#2314
// review). context.Cause(ctx) is still the signal's "… signal received".
// #2392: caught reports the signal (nil if none), so a `--once` run it
// stopped exits 130 or 143. A signal still undelivered as stop releases them
// isn't reported: stop is for when the agent is done.
func notifyContext(parent context.Context) (ctx context.Context, caught func() os.Signal, stop func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	ctx, cancel := context.WithCancelCause(parent)
	var mu sync.Mutex
	var got os.Signal
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		select {
		case sig := <-ch:
			signal.Stop(ch)
			mu.Lock()
			got = sig
			mu.Unlock()
			// signal.NotifyContext's cause reads so. #2991: a stopSignal.
			cancel(&stopSignal{sig})
		case <-ctx.Done():
			signal.Stop(ch)
		}
	}()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel(nil)
			<-exited
		})
	}
	caught = func() os.Signal {
		mu.Lock()
		defer mu.Unlock()
		return got
	}
	return ctx, caught, stop
}

// cancelOnSignals is cancelOnSignal for the signals delivered to ch, which
// release stops delivering: signal.Stop for cancelOnSignal, and a test's own
// channel for a test. A signal cancels ctx with a *stopSignal as its cause
// (#2991), as the one stop finds still in ch does; stop otherwise cancels it
// with none.
func cancelOnSignals(parent context.Context, ch chan os.Signal, release func()) (ctx context.Context,
	caught func() os.Signal, stop func()) {
	ctx, cancel := context.WithCancelCause(parent)

	var mu sync.Mutex
	var got os.Signal
	record := func(sig os.Signal) {
		mu.Lock()
		defer mu.Unlock()
		if got == nil {
			got = sig
		}
	}
	done, exited := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(exited)
		select {
		case sig := <-ch:
			release()
			record(sig)
			cancel(&stopSignal{sig})
		case <-done:
		}
	}()

	// #2038: stop waits for the goroutine, then keeps a signal still in ch.
	// One delivered before the release but not yet taken was lost when the
	// goroutine's select picked done, or was recorded only after the caller
	// read caught, and the command exited 0 saying nothing of it. Once
	// release returns, nothing more is delivered to ch, so the drain can't
	// miss one.
	var once sync.Once
	stop = func() {
		once.Do(func() {
			release()
			close(done)
			<-exited
			select {
			case sig := <-ch:
				record(sig)
				cancel(&stopSignal{sig})
			default:
			}
			cancel(nil)
		})
	}
	caught = func() os.Signal {
		mu.Lock()
		defer mu.Unlock()
		return got
	}
	return ctx, caught, stop
}
