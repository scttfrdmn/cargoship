package manifest

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/aws/smithy-go"
)

// Which failure of a restore is the signal's (#2619, the #2646 review's
// fifth and sixth rounds). A file's failure counts as the cancellation's
// (RestoreStats.Canceled) only when the restore's context was cancelled and
// the failure derives from an S3 read that didn't arrive in full, or the
// cancellation stopped the file before its read. A GET cut, or a body cut
// (s3Body), fails the read with a cutReadError, which the decoder, tar and
// the writers pass up in the failure's error: the failure is the cut's when
// the cut reached it, not when the body was cut by the time the failure was
// judged. A decoder reads a chunk ahead of its extraction, and goes on
// reading after a member fails, so a cut can land after a failure of the
// stored data's own, which it didn't cause. Nor does the error's shape
// decide: a body read in full can still fail as a truncation, which is the
// stored object's own.

// errShortBody is what a shortBodyError is (errors.Is): a body that ended,
// cleanly, short of the size the manifest records for its object.
var errShortBody = errors.New("the body ended short of its object's recorded size")

// shortBodyError is a body that ended, cleanly, short of the size the
// manifest records for its object, as it streamed (openChunkStream), so
// short of the length its answer declared too: an object whose declared
// length is short is refused before its read (truncatedObjectError). It is
// a GET cut, as HTTP/1 through a proxy may end one a cancellation cuts.
type shortBodyError struct{ error }

// Unwrap returns the failure.
func (e *shortBodyError) Unwrap() error { return e.error }

// Is reports whether target is errShortBody.
func (e *shortBodyError) Is(target error) bool { return target == errShortBody }

// cutShaped is whether err, the error a GET or a read of its body failed
// with, is what cutting the request gives: the cancellation, an unexpected
// EOF, a body that ended short of its recorded size, a closed or reset
// connection, an HTTP/2 body closed under its read. A timeout of any kind
// never is, nor a failure to connect, as a dial's or TLS's, the
// cancellation's aside: a signal cancels, it doesn't time out. Nor is an S3
// error with a service code (AccessDenied, NoSuchKey, InvalidObjectState):
// S3 answered. Anything else isn't either: in doubt, a failure is the
// file's own.
func cutShaped(err error) bool {
	if err == nil || s3Answered(err) || timedOut(err) {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return true
	}
	if connectFailed(err) {
		return false
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, errShortBody) || errors.Is(err, net.ErrClosed) ||
		connReset(err) {
		return true
	}
	// Said, not wrapped, where there is no error to match: http2's isn't
	// exported, and a %v of net.ErrClosed keeps only its words. A reset has
	// its errno, and is matched by it (connReset).
	msg := err.Error()
	return strings.Contains(msg, "http2: response body closed") || strings.Contains(msg, net.ErrClosed.Error())
}

// connReset is whether err holds a connection reset's errno: ECONNRESET,
// or, on Windows, WSAECONNRESET (wsaReset), which a reset gives there, as
// "An existing connection was forcibly closed by the remote host" (#2646
// review, seventh round). It was matched by Unix's words, "connection reset
// by peer", so a reset a Ctrl-C caused on Windows was the file's own.
func connReset(err error) bool {
	return errors.Is(err, syscall.ECONNRESET) || wsaReset(err)
}

// s3Answered is whether err holds an S3 error with a service code, as
// AccessDenied, NoSuchKey or InvalidObjectState: S3 answered the GET.
func s3Answered(err error) bool {
	var api smithy.APIError
	return errors.As(err, &api) && api.ErrorCode() != ""
}

// timedOut is whether err is a timeout of any kind: the context's deadline,
// or a network error that says it timed out. None is a signal's.
func timedOut(err error) bool {
	var netErr net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &netErr) && netErr.Timeout()
}

// connectFailed is whether err is a failure to connect: a dial's, or a TLS
// handshake's or certificate's.
func connectFailed(err error) bool {
	var (
		op       *net.OpError
		record   tls.RecordHeaderError
		alert    tls.AlertError
		verify   *tls.CertificateVerificationError
		unknown  x509.UnknownAuthorityError
		invalid  x509.CertificateInvalidError
		hostname x509.HostnameError
	)
	return errors.As(err, &op) && op.Op == "dial" || errors.As(err, &record) || errors.As(err, &alert) ||
		errors.As(err, &verify) || errors.As(err, &unknown) || errors.As(err, &invalid) || errors.As(err, &hostname)
}

// cutReadError is a failure that derives from an S3 read that didn't
// arrive in full: its GET failed as a cut request does (cutGet), or its body
// was cut, as s3Body fails the read. It is not an io.EOF or an
// io.ErrUnexpectedEOF, so no decoder or tar takes it for the end of its
// stream, and each passes it up as it is: the failure it ends in holds it,
// and is the cancellation's once the context is cancelled.
type cutReadError struct{ error }

// Unwrap returns the failure.
func (e *cutReadError) Unwrap() error { return e.error }

// cutIfCut is err, marked as derived from a cut read (cutReadError) when
// cut is set.
func cutIfCut(err error, cut bool) error {
	if err == nil || !cut {
		return err
	}
	var already *cutReadError
	if errors.As(err, &already) {
		return err
	}
	return &cutReadError{err}
}

// cutGet is err, the failure of a GET, marked as a cut read when it is
// cut-shaped.
func cutGet(err error) error {
	return cutIfCut(err, cutShaped(err))
}

// s3Body is the body of one S3 GET a restore reads (#2646 review, fifth and
// sixth rounds): chunks', frames' and direct objects'. It records how the
// body ended: in full, at io.EOF after exactly the length its answer
// declared, or cut, at a cut-shaped error or at its end short of that
// length, io.EOF or the SDK's checksum check made there (endedMismatched).
// A cut fails the read with a cutReadError, and every read after it with
// the same: a clean end short of the length is an io.ErrUnexpectedEOF, as
// net/http makes one of a body short of its Content-Length. declared is the
// Content-Length, or, when the answer reports none, the length it says
// otherwise, or the size the manifest records, or -1 when none is known:
// then io.EOF is taken for in full, as in doubt a failure is the file's own.
// Safe for a cut's report from another goroutine than the reader's.
type s3Body struct {
	r        io.Reader
	declared int64
	n        int64 // read so far; the reader's alone
	mu       sync.Mutex
	complete bool
	cutErr   *cutReadError
	closer   io.Closer
}

// newS3Body wraps r, the body of a GET whose answer declared declared bytes
// (-1 when unknown), closed by closer.
func newS3Body(r io.Reader, declared int64, closer io.Closer) *s3Body {
	return &s3Body{r: r, declared: declared, closer: closer}
}

// Read implements io.Reader, records how the body ended, and fails a read
// the body was cut at, and every one after it, with a cutReadError.
func (b *s3Body) Read(p []byte) (int, error) {
	b.mu.Lock()
	cut := b.cutErr
	b.mu.Unlock()
	if cut != nil {
		return 0, cut
	}
	n, err := b.r.Read(p)
	b.n += int64(n)
	switch {
	case err == nil:
	case err == io.EOF || endedMismatched(err):
		if b.declared >= 0 && b.n < b.declared {
			end := err
			if end == io.EOF {
				end = io.ErrUnexpectedEOF
			}
			return n, b.cutBy(fmt.Errorf("the body ended after %d of the %d bytes declared: %w", b.n, b.declared, end))
		}
		if err == io.EOF {
			b.mu.Lock()
			b.complete = true
			b.mu.Unlock()
		}
	case cutShaped(err):
		return n, b.cutBy(err)
	}
	return n, err
}

// cutBy records the body as cut by err, and returns the cutReadError every
// read of it fails with from now on.
func (b *s3Body) cutBy(err error) error {
	cut := &cutReadError{err}
	b.mu.Lock()
	b.cutErr = cut
	b.mu.Unlock()
	return cut
}

// endedMismatched is whether err is the SDK's check of a body's checksum,
// made as the body ends, failing: the end of a body all the same, short of
// its length or not. A body with no length declared, cut cleanly, as HTTP/1
// through a proxy can end one, ends so, as the bytes that arrived don't
// match the object's checksum. Said, not typed: the SDK's error type is
// internal.
func endedMismatched(err error) bool {
	return strings.HasPrefix(err.Error(), "checksum did not match: ")
}

// Close closes the body.
func (b *s3Body) Close() error {
	if b.closer == nil {
		return nil
	}
	return b.closer.Close()
}

// cut is whether the body was cut: it ended at a cut-shaped error, or at
// io.EOF short of its declared length. A nil body (a cached object) wasn't.
func (b *s3Body) cut() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cutErr != nil
}

// refusal is whether err holds a refusal of a file's own: of its path or
// what is at its name (errRefusingToRestore, a refusal as it is written, a
// name Windows can't create), or the guard's of the data's storage
// (trustRefusal). A cut read doesn't make one the cancellation's.
func refusal(err error) bool {
	var unwritable *unwritableError
	return errors.Is(err, errRefusingToRestore) || isWriteRefusal(err) || errors.As(err, &unwritable) || trustRefusal(err)
}

// signalsFailure is whether err, a failure recorded once the restore's
// context was cancelled, is the cancellation's: it derives from a read that
// was cut (cutReadError), and isn't a refusal; or the cancellation stopped
// the file before its read arrived (context.Canceled, a check or a wait the
// cancellation ended), and it holds no failure of its own (ownFailure), no
// timeout and no S3 error.
func signalsFailure(err error) bool {
	var cut *cutReadError
	if errors.As(err, &cut) {
		return !refusal(err)
	}
	return errors.Is(err, context.Canceled) && !ownFailure(err) && !timedOut(err) && !s3Answered(err)
}

// IsOwnFailure reports whether err holds a failure of a restore's own, one
// a signal never caused: data that doesn't match the manifest, a refusal of
// a file's path or of what is at its name, or the guard's verdict on the
// manifest or the data's storage (#2646 review, fifth round). A command's
// outcome reports such an error as it is, not as an interruption.
func IsOwnFailure(err error) bool {
	return err != nil && ownFailure(err)
}

// answerRange is the length of the range a ranged GET's answer holds, as
// its Content-Range, contentRange, says ("bytes 100-199/1000"), or asked,
// the length the GET asked for, when it says none that parses.
func answerRange(contentRange string, asked int64) int64 {
	spec, ok := strings.CutPrefix(contentRange, "bytes ")
	if !ok {
		return asked
	}
	spec, _, _ = strings.Cut(spec, "/")
	from, to, ok := strings.Cut(spec, "-")
	if !ok {
		return asked
	}
	first, err := strconv.ParseInt(from, 10, 64)
	if err != nil {
		return asked
	}
	last, err := strconv.ParseInt(to, 10, 64)
	if err != nil || first < 0 || last < first {
		return asked
	}
	return last - first + 1
}
