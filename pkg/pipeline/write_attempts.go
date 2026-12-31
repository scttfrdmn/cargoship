package pipeline

import (
	"net/http"
	"sync"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// WriteAttempts records the requests a write sends, to tell a write S3
// refused, which stored nothing, from one that may yet be stored though it
// failed (#1791 review, #3136). The SDK retries a request that got no
// answer, and a retry's refusal doesn't undo an earlier attempt: S3 can
// store an attempt it got and didn't answer after a read of the key found
// nothing there. Balance (#1791), the final manifest's write and a
// deletion-only sync version's (#3136) each record theirs.
//
// The zero value is ready to use. It is safe for concurrent use.
type WriteAttempts struct {
	mu      sync.Mutex
	sent    int // requests sent
	refused int // of those, the ones S3 refused (refusedStatus)
}

// Client returns c with each request it sends recorded in a. A nil c
// returns nil.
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
	})
}

// RefusedEach reports whether S3 refused every request sent through a's
// clients, which is so of a write refused before it sent any: either way,
// nothing was stored, and nothing can be later. A nil a recorded nothing,
// so it can't tell, and reports false.
func (a *WriteAttempts) RefusedEach() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.refused == a.sent
}

// record counts a request that S3 answered with resp, or that failed with
// err.
func (a *WriteAttempts) record(resp *http.Response, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sent++
	if err == nil && resp != nil && refusedStatus(resp.StatusCode) {
		a.refused++
	}
}

// attemptRecorder is the HTTP client of a WriteAttempts' client: it sends
// each request with next, and records it in attempts.
type attemptRecorder struct {
	next     s3.HTTPClient
	attempts *WriteAttempts
}

// Do sends r with next, and records how S3 answered it.
func (c attemptRecorder) Do(r *http.Request) (*http.Response, error) {
	resp, err := c.next.Do(r)
	c.attempts.record(resp, err)
	return resp, err
}

// refusedStatus reports whether status, S3's answer to a request, says it
// did nothing of it: a 4xx, or 501 Not Implemented, which S3 answers a
// request for something it doesn't implement, as a store without
// conditional writes answers a conditional one (#3138). Any other answer to
// a write, a 5xx among them, may come after S3 stored it.
func refusedStatus(status int) bool {
	return (status >= 400 && status < 500) || status == http.StatusNotImplemented
}
