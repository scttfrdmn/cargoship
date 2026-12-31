package pipeline

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	smithy "github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// #2880 review, round 7: a PUT S3 refused is one it answered with an
// error, which says it stored nothing. Round 6 counted it with a PUT whose
// answer was lost, which S3 may have stored, so a run whose every PUT was
// denied (a wrong IAM policy, the most common failure of a first run) left
// a 7-day budget reservation for data it never stored, and each retry,
// under a new upload ID, left another.

// #2880 review, round 8: and a write that never went out stored nothing
// either: one whose credentials couldn't be had (an expired SSO session),
// one whose connection was never made (a dial or DNS error), and one the
// run never sent, as when the file couldn't be read before its PUT. Each
// retry of such a run left a reservation. And an attempt whose answer was
// lost may be stored after a later one was answered as stored, and after
// a listing and delete of what the run stored (lost).

// writeAnswers is how S3 answered the attempts of the writes a run sent
// for one object: each attempt of each PutObject, CreateMultipartUpload,
// UploadPart and CompleteMultipartUpload, as the SDK sent it, its retries
// included (recordWriteAnswers). It is safe for concurrent use, as the
// parts of a multipart upload are sent at once.
type writeAnswers struct {
	mu sync.Mutex
	// called is set once the run made a call that may send a write of the
	// object (call).
	called bool
	// started is set once a write of the object started on a client that
	// records its attempts (recordWriteAnswers): its attempts, if any, are
	// recorded.
	started bool
	// unsure is set once an attempt of a write that stores data
	// (dataWrite) was sent and wasn't refused: it succeeded, its answer was
	// lost, it timed out or was cancelled, or S3 answered it with a 5xx, so
	// S3 may hold what it sent.
	unsure bool
	// unsureN counts those attempts, so a call can tell whether one of its
	// own was (mayHaveStored, #3153).
	unsureN int
	// lost is set once such an attempt was sent and got no answer at all:
	// S3 may store it later than a later attempt's answer, or a listing.
	lost bool
}

// dataWrite reports whether op, an S3 operation's name, stores data: an
// object, or a part of one. CreateMultipartUpload stores none.
func dataWrite(op string) bool {
	switch op {
	case "PutObject", "UploadPart", "CompleteMultipartUpload":
		return true
	}
	return false
}

// call records that the run is making a call that may send a write of the
// object, its writeAnswers on the call's context (withWriteAnswers). Until
// it does, the run sent nothing of it.
func (a *writeAnswers) call() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.called = true
}

// start records that a write, op, of the object started on a client that
// records its attempts.
func (a *writeAnswers) start(op string) {
	if !dataWrite(op) && op != "CreateMultipartUpload" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.started = true
}

// note records an attempt of op, which returned err; transmitted is
// whether it reached the point its request is sent from
// (writeTransmitMiddleware).
func (a *writeAnswers) note(op string, transmitted bool, err error) {
	if !dataWrite(op) || WriteRefused(err) || unsent(transmitted, err) {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.unsure = true
	a.unsureN++
	if err != nil && !answered(err) {
		a.lost = true
	}
}

// answered reports whether err, an attempt's, is S3's answer to it: an HTTP
// response, an error one. The SDK wraps the error of an attempt whose
// request got no response in a response error too, of a response with no
// status, around the HTTP client's error (smithyhttp.RequestSendError) or
// the cancel's.
func answered(err error) bool {
	var send *smithyhttp.RequestSendError
	if errors.As(err, &send) {
		return false
	}
	var canceled *smithy.CanceledError
	if errors.As(err, &canceled) {
		return false
	}
	var resp *awshttp.ResponseError
	return errors.As(err, &resp) && resp.HTTPStatusCode() != 0
}

// unsent reports whether an attempt that returned err certainly sent
// nothing to S3: it failed before its request was sent (transmitted
// false), with an error that sending it can't return; or its connection
// was never made (neverConnected). A nil err, and an answer, were sent.
func unsent(transmitted bool, err error) bool {
	if err == nil {
		return false
	}
	var send *smithyhttp.RequestSendError
	if errors.As(err, &send) {
		return neverConnected(send.Err)
	}
	if transmitted {
		return false
	}
	var resp *awshttp.ResponseError
	var canceled *smithy.CanceledError
	var unread *smithy.DeserializationError
	return !errors.As(err, &resp) && !errors.As(err, &canceled) && !errors.As(err, &unread)
}

// neverConnected reports whether err, an HTTP client's, is that of a
// connection that was never made: its name didn't resolve, or its dial
// failed. A request is written only to a connection that was made, and Go's
// transport retries a PUT on another connection only when it wrote nothing
// to the first. A proxy's CONNECT that failed isn't one: its dial was made.
func neverConnected(err error) bool {
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return true
	}
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

// storesNothing reports whether S3 holds nothing the run sent of the
// object: each attempt that was sent of a write of it that stores data was
// refused (WriteRefused), and either the run made no call that may send
// one (call) or a write of it started on a client that records its
// attempts. A call whose writes weren't recorded may have sent one. A nil
// a, of an object whose writes weren't recorded, stores something.
func (a *writeAnswers) storesNothing() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.unsure && (!a.called || a.started)
}

// unsureAttempts is how many attempts of the writes of the object that store
// data were sent and not refused so far (note). A call takes it before it
// sends its write, for mayHaveStored. Zero for a nil a.
func (a *writeAnswers) unsureAttempts() int {
	if a == nil {
		return 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.unsureN
}

// mayHaveStored reports whether a write of the object that returned err may
// have stored what it sent, since is unsureAttempts as the write started
// (#3153): it succeeded, or an attempt of it was sent and not refused, as one
// whose answer was lost or was a 5xx, which S3 can still store. The last
// attempt's refusal doesn't undo an attempt before it. A write each of whose
// attempts S3 refused, or that never sent one, stored nothing, as the final
// manifest's write is settled (WriteAttempts.RefusedEach, #3136).
//
// Of a client that doesn't record its attempts (a nil a, or no write of the
// object started on one), only err can tell: a write S3 refused
// (WriteRefused) stored nothing, and any other may have stored it.
func (a *writeAnswers) mayHaveStored(since int, err error) bool {
	if err == nil {
		return true
	}
	if a == nil {
		return !WriteRefused(err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.started {
		return !WriteRefused(err)
	}
	return a.unsureN > since
}

// lostAny reports whether an attempt of a write of the object that stores
// data was sent and got no answer (#2880 review, round 8): S3 may store it
// after a later attempt was answered as stored, and after a listing and
// delete of what the run stored. False for a nil a.
func (a *writeAnswers) lostAny() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lost
}

// writeAnswersKey is the context key of the writeAnswers an operation's
// attempts report to.
type writeAnswersKey struct{}

// withWriteAnswers is ctx with a as the writeAnswers the writes sent on it
// report to, through a client that records them (recordWriteAnswers).
func withWriteAnswers(ctx context.Context, a *writeAnswers) context.Context {
	return context.WithValue(ctx, writeAnswersKey{}, a)
}

// writeAnswersOf is the writeAnswers on ctx (withWriteAnswers), or nil.
func writeAnswersOf(ctx context.Context) *writeAnswers {
	a, _ := ctx.Value(writeAnswersKey{}).(*writeAnswers)
	return a
}

// recordWriteAnswers is the S3 option that has each attempt of an
// operation report how it ended to the writeAnswers on its context
// (withWriteAnswers), if there is one.
func recordWriteAnswers(o *s3.Options) {
	o.APIOptions = append(o.APIOptions, addWriteAnswers)
}

// answeringClient is client recording each attempt of its operations
// (recordWriteAnswers); nil for a nil client.
func answeringClient(client *s3.Client) *s3.Client {
	if client == nil {
		return nil
	}
	return s3.New(client.Options(), recordWriteAnswers)
}

// writeStartMiddleware reports that op, the operation its stack sends,
// started, to the writeAnswers on its context, before anything else of
// the operation runs.
type writeStartMiddleware struct{ op string }

// ID identifies the middleware.
func (writeStartMiddleware) ID() string { return "CargoShipWriteStart" }

// HandleInitialize reports the start, then runs the operation.
func (m writeStartMiddleware) HandleInitialize(ctx context.Context, in middleware.InitializeInput,
	next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
	if a := writeAnswersOf(ctx); a != nil {
		a.start(m.op)
	}
	return next.HandleInitialize(ctx, in)
}

// writeAttempt is one attempt of an operation: whether it reached the
// point its request is sent from (writeTransmitMiddleware).
type writeAttempt struct{ transmitted atomic.Bool }

// writeAttemptKey is the context key of an attempt's writeAttempt.
type writeAttemptKey struct{}

// writeAnswerMiddleware reports each attempt of op, the operation its
// stack sends, to the writeAnswers on the attempt's context.
type writeAnswerMiddleware struct{ op string }

// writeAnswerMiddlewareID identifies writeAnswerMiddleware in a stack.
const writeAnswerMiddlewareID = "CargoShipWriteAnswers"

// ID identifies the middleware.
func (writeAnswerMiddleware) ID() string { return writeAnswerMiddlewareID }

// HandleFinalize sends the attempt, then reports how it ended.
func (m writeAnswerMiddleware) HandleFinalize(ctx context.Context, in middleware.FinalizeInput, next middleware.FinalizeHandler) (
	middleware.FinalizeOutput, middleware.Metadata, error) {
	a := writeAnswersOf(ctx)
	if a == nil {
		return next.HandleFinalize(ctx, in)
	}
	at := &writeAttempt{}
	out, md, err := next.HandleFinalize(context.WithValue(ctx, writeAttemptKey{}, at), in)
	a.note(m.op, at.transmitted.Load(), err)
	return out, md, err
}

// writeTransmitMiddleware marks, on the attempt's writeAttempt, that the
// attempt reached the end of the stack, from which its request is sent.
type writeTransmitMiddleware struct{}

// ID identifies the middleware.
func (writeTransmitMiddleware) ID() string { return "CargoShipWriteTransmit" }

// HandleDeserialize marks the attempt, then sends it.
func (writeTransmitMiddleware) HandleDeserialize(ctx context.Context, in middleware.DeserializeInput,
	next middleware.DeserializeHandler) (middleware.DeserializeOutput, middleware.Metadata, error) {
	if at, ok := ctx.Value(writeAttemptKey{}).(*writeAttempt); ok {
		at.transmitted.Store(true)
	}
	return next.HandleDeserialize(ctx, in)
}

// addWriteAnswers puts writeStartMiddleware first in stack, before
// anything of the operation can fail; writeAnswerMiddleware just after the
// retry loop, as the SDK's own per-attempt interceptors are, so it sees
// every attempt, or at the end of the finalize step when there is no retry
// loop; and writeTransmitMiddleware last, just before the request is sent.
// A stack that has them already is left as it is.
func addWriteAnswers(stack *middleware.Stack) error {
	if _, ok := stack.Finalize.Get(writeAnswerMiddlewareID); ok {
		return nil
	}
	if err := stack.Initialize.Add(writeStartMiddleware{op: stack.ID()}, middleware.Before); err != nil {
		return err
	}
	m := writeAnswerMiddleware{op: stack.ID()}
	var err error
	if _, ok := stack.Finalize.Get("Retry"); ok {
		err = stack.Finalize.Insert(m, "Retry", middleware.After)
	} else {
		err = stack.Finalize.Add(m, middleware.After)
	}
	if err != nil {
		return err
	}
	return stack.Deserialize.Add(writeTransmitMiddleware{}, middleware.After)
}
