package pipeline

import (
	"context"
	"net/http"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/middleware"
)

// WriteAttempts records the attempts of the PutObjects a write sends, to
// tell a write that stored nothing from one that may yet be stored though it
// failed (#1791 review, #3136). The SDK retries an attempt that got no
// answer, and a retry's refusal doesn't undo an earlier attempt: S3 can
// store an attempt it got and didn't answer after a read of the key found
// nothing there. Balance (#1791), the final manifest's write and a
// deletion-only sync version's (#3136) each record theirs.
//
// Only a PutObject's attempts count, each for the object it writes: a read
// of the key the write makes, as its conditional write's read-back does,
// stores nothing, and its 404 is no refusal (#3136 review, round 1).
//
// The zero value is ready to use. It is safe for concurrent use.
type WriteAttempts struct {
	mu      sync.Mutex
	objects map[string]*writeTally // by objectName
}

// writeTally counts the attempts of the PutObjects of one object.
type writeTally struct {
	sent    int // attempts sent
	refused int // of those, the ones that stored nothing (refusedAttempt)
}

// Client returns c with each attempt of a PutObject it sends recorded in a.
// A nil c returns nil.
func (a *WriteAttempts) Client(c *s3.Client) *s3.Client {
	if c == nil {
		return nil
	}
	return s3.New(c.Options(), func(o *s3.Options) {
		next := o.HTTPClient
		if next == nil {
			next = awshttp.NewBuildableClient()
		}
		o.HTTPClient = attemptRecorder{next: next, attempts: a}
		o.APIOptions = append(o.APIOptions, addPutTarget)
	})
}

// RefusedEach reports whether each attempt of a PutObject of key in bucket
// sent through a's clients stored nothing: S3 refused it, or its connection
// was never made (refusedAttempt). So is a write that sent none: either
// way, nothing was stored, and nothing can be later. A nil a recorded
// nothing, so it can't tell, and reports false.
func (a *WriteAttempts) RefusedEach(bucket, key string) bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	t := a.objects[objectName(bucket, key)]
	return t == nil || t.refused == t.sent
}

// record counts an attempt of a PutObject of object that S3 answered with
// resp, or that failed with err.
func (a *WriteAttempts) record(object string, resp *http.Response, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.objects == nil {
		a.objects = make(map[string]*writeTally)
	}
	t := a.objects[object]
	if t == nil {
		t = &writeTally{}
		a.objects[object] = t
	}
	t.sent++
	if refusedAttempt(resp, err) {
		t.refused++
	}
}

// refusedAttempt reports whether an attempt of a write, which S3 answered
// with resp, or which failed with err, an HTTP client's, stored nothing and
// can store nothing later: S3 refused it (refusedStatus), or its connection
// was never made (neverConnected), so nothing of it was sent (#3136 review,
// round 1). An attempt whose connection was made, and that failed after,
// with a reset or a timeout, may have sent all of it.
func refusedAttempt(resp *http.Response, err error) bool {
	if err != nil {
		return neverConnected(err)
	}
	return resp != nil && refusedStatus(resp.StatusCode)
}

// objectName names the object at key in bucket.
func objectName(bucket, key string) string { return bucket + "/" + key }

// putTargetKey is the context key of the object a PutObject's attempts
// write (putTargetMiddleware), by objectName.
type putTargetKey struct{}

// putTargetMiddleware puts the object a PutObject writes on its context, so
// its attempts are recorded for it (attemptRecorder). It does nothing in
// another operation's stack.
type putTargetMiddleware struct{}

// putTargetMiddlewareID identifies putTargetMiddleware in a stack.
const putTargetMiddlewareID = "CargoShipWriteAttemptsTarget"

// ID identifies the middleware.
func (putTargetMiddleware) ID() string { return putTargetMiddlewareID }

// HandleInitialize puts the PutObject's object on its context, then runs
// the operation.
func (putTargetMiddleware) HandleInitialize(ctx context.Context, in middleware.InitializeInput,
	next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
	if put, ok := in.Parameters.(*s3.PutObjectInput); ok {
		ctx = context.WithValue(ctx, putTargetKey{}, objectName(aws.ToString(put.Bucket), aws.ToString(put.Key)))
	}
	return next.HandleInitialize(ctx, in)
}

// addPutTarget adds putTargetMiddleware to stack, unless it has it already.
func addPutTarget(stack *middleware.Stack) error {
	if _, ok := stack.Initialize.Get(putTargetMiddlewareID); ok {
		return nil
	}
	return stack.Initialize.Add(putTargetMiddleware{}, middleware.After)
}

// attemptRecorder is the HTTP client of a WriteAttempts' client: it sends
// each request with next, and records each attempt of a PutObject in
// attempts.
type attemptRecorder struct {
	next     s3.HTTPClient
	attempts *WriteAttempts
}

// Do sends r with next, and records how S3 answered it when it is an
// attempt of a PutObject.
func (c attemptRecorder) Do(r *http.Request) (*http.Response, error) {
	resp, err := c.next.Do(r)
	if object, ok := r.Context().Value(putTargetKey{}).(string); ok {
		c.attempts.record(object, resp, err)
	}
	return resp, err
}

// refusedStatus reports whether status, S3's answer to a write, says it
// stored nothing of it: a 4xx, or 501 Not Implemented, which S3 answers a
// request for something it doesn't implement, as a store without
// conditional writes answers a conditional one (#3138). Not 412
// PreconditionFailed or 409 ConditionalRequestConflict: each says an object
// is at the key, or is about to be, which can be this write's own, from an
// earlier attempt (#3136 review, round 1). Any other answer, a 5xx among
// them, may come after S3 stored it.
func refusedStatus(status int) bool {
	switch status {
	case http.StatusPreconditionFailed, http.StatusConflict:
		return false
	}
	return (status >= 400 && status < 500) || status == http.StatusNotImplemented
}
