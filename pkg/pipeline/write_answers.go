package pipeline

import (
	"context"
	"sync"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/middleware"
)

// #2880 review, round 7: a PUT S3 refused is one it answered with an
// error, which says it stored nothing. Round 6 counted it with a PUT whose
// answer was lost, which S3 may have stored, so a run whose every PUT was
// denied (a wrong IAM policy, the most common failure of a first run) left
// a 7-day budget reservation for data it never stored, and each retry,
// under a new upload ID, left another.

// writeAnswers is how S3 answered the attempts of the writes a run sent
// for one object: each attempt of each PutObject, CreateMultipartUpload,
// UploadPart and CompleteMultipartUpload, as the SDK sent it, its retries
// included (recordWriteAnswers). It is safe for concurrent use, as the
// parts of a multipart upload are sent at once.
type writeAnswers struct {
	mu sync.Mutex
	// seen is set once an attempt of a write of the object was sent.
	seen bool
	// unsure is set once an attempt of a write that stores data
	// (dataWrite) wasn't refused: it succeeded, its answer was lost, it
	// timed out or was cancelled, or S3 answered it with a 5xx, so S3 may
	// hold what it sent.
	unsure bool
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

// note records an attempt of op, which returned err.
func (a *writeAnswers) note(op string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seen = true
	if dataWrite(op) && !WriteRefused(err) {
		a.unsure = true
	}
}

// refused reports whether S3 refused, with an error answer (WriteRefused),
// every attempt of every write of the object that stores data, and an
// attempt of a write of it was sent: S3 holds nothing the run sent of it.
// A nil a, of an object whose writes weren't recorded, is never refused.
func (a *writeAnswers) refused() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.seen && !a.unsure
}

// writeAnswersKey is the context key of the writeAnswers an operation's
// attempts report to.
type writeAnswersKey struct{}

// withWriteAnswers is ctx with a as the writeAnswers the writes sent on it
// report to, through a client that records them (recordWriteAnswers).
func withWriteAnswers(ctx context.Context, a *writeAnswers) context.Context {
	return context.WithValue(ctx, writeAnswersKey{}, a)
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
	out, md, err := next.HandleFinalize(ctx, in)
	if a, ok := ctx.Value(writeAnswersKey{}).(*writeAnswers); ok && a != nil {
		a.note(m.op, err)
	}
	return out, md, err
}

// addWriteAnswers puts writeAnswerMiddleware in stack just after the retry
// loop, as the SDK's own per-attempt interceptors are, so it sees every
// attempt; at the end of the finalize step when there is no retry loop. A
// stack that has it already is left as it is.
func addWriteAnswers(stack *middleware.Stack) error {
	if _, ok := stack.Finalize.Get(writeAnswerMiddlewareID); ok {
		return nil
	}
	m := writeAnswerMiddleware{op: stack.ID()}
	if _, ok := stack.Finalize.Get("Retry"); ok {
		return stack.Finalize.Insert(m, "Retry", middleware.After)
	}
	return stack.Finalize.Add(m, middleware.After)
}
