package pipeline

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Answers scriptedHTTP gives that aren't statuses.
const (
	answerLost        = 0  // the connection was made, and reset before an answer
	answerDialRefused = -1 // the dial was refused: no connection was made
	answerNoSuchHost  = -2 // the endpoint's name didn't resolve
	answerBrokenPipe  = -3 // the connection was made, and the request's write failed
	answerTimedOut    = -4 // the connection was made, and no answer came in time
	answerProxyDial   = -5 // the dial of a proxy failed
)

// scriptedHTTP answers the requests sent to it with answers, in turn: a
// status, or one of the answers above, each the error the HTTP client
// returns.
type scriptedHTTP struct {
	mu      sync.Mutex
	answers []int
	sent    int
}

func (s *scriptedHTTP) Do(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	answer := s.answers[min(s.sent, len(s.answers)-1)]
	s.sent++
	if answer <= 0 {
		return nil, &url.Error{Op: r.Method, URL: r.URL.String(), Err: transportError(answer)}
	}
	body := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>Code%d</Code><Message>cargoship-test #3136</Message></Error>`, answer)
	if answer == http.StatusOK || r.Method == http.MethodHead {
		body = ""
	}
	return &http.Response{
		StatusCode: answer, Status: fmt.Sprintf("%d %s", answer, http.StatusText(answer)),
		Header: http.Header{"Content-Type": []string{"application/xml"}},
		Body:   io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)),
		Request: r, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
	}, nil
}

// transportError is the error Go's transport returns for answer, one of
// scriptedHTTP's that isn't a status.
func transportError(answer int) error {
	addr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
	switch answer {
	case answerDialRefused:
		return &net.OpError{Op: "dial", Net: "tcp", Addr: addr, Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	case answerNoSuchHost:
		return &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "s3.cargoship-test.invalid",
			IsNotFound: true}}
	case answerBrokenPipe:
		return &net.OpError{Op: "write", Net: "tcp", Addr: addr, Err: os.NewSyscallError("write", syscall.EPIPE)}
	case answerTimedOut:
		return &net.OpError{Op: "read", Net: "tcp", Addr: addr, Err: os.ErrDeadlineExceeded}
	case answerProxyDial:
		return &net.OpError{Op: "proxyconnect", Net: "tcp", Err: &net.OpError{Op: "dial", Net: "tcp", Addr: addr,
			Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}}
	}
	return &net.OpError{Op: "read", Net: "tcp", Addr: addr, Err: os.NewSyscallError("read", syscall.ECONNRESET)}
}

// scriptedClient is an S3 client that sends each request to script, and
// retries as the SDK does, three attempts, without waiting.
func scriptedClient(script *scriptedHTTP) *s3.Client {
	return s3.New(s3.Options{
		Region: "us-east-1", BaseEndpoint: aws.String("http://127.0.0.1:1"), UsePathStyle: true,
		Credentials: aws.AnonymousCredentials{}, HTTPClient: script,
		Retryer: retry.NewStandard(func(o *retry.StandardOptions) {
			o.MaxAttempts = 3
			o.Backoff = retry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
			o.Retryables = append(o.Retryables, retry.RetryableErrorCode{Codes: map[string]struct{}{"Code400": {}}})
		}),
	})
}

// putObject sends a PutObject of key in bucket b through c.
func putObject(c *s3.Client, key string) {
	_, _ = c.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String("b"), Key: aws.String(key),
		Body: bytes.NewReader([]byte("cargoship-test #3136"))})
}

// TestWriteAttempts pins #3136's count: a write S3 refused at each attempt
// stored nothing, and can store nothing later; any attempt it didn't refuse,
// whose answer was lost or was a 5xx, may yet be stored, whatever the
// attempts after it got. 501 NotImplemented is a refusal (#3138). Each
// attempt of a PutObject through the recording client counts, its retries
// included.
//
// #3136 review, round 1: an attempt whose connection was never made, its
// dial refused or its name unresolved, sent nothing, so it is counted as
// refused; one whose connection was made and then failed, before an answer
// or as its body was sent, is not, nor is a proxy's failed dial. Nor is a
// 412 or a 409: each says an object is at the key, or is about to be, which
// can be this write's own.
func TestWriteAttempts(t *testing.T) {
	for _, c := range []struct {
		name     string
		answers  []int // S3's answer to each attempt
		wantSent int
		want     bool
	}{
		{"403", []int{http.StatusForbidden}, 1, true},
		{"a retried 400 at each attempt", []int{http.StatusBadRequest}, 3, true},
		{"501", []int{http.StatusNotImplemented}, 1, true},
		{"412", []int{http.StatusPreconditionFailed}, 1, false},
		{"409", []int{http.StatusConflict}, 1, false},
		{"lost at each attempt", []int{answerLost}, 3, false},
		{"503, then 403", []int{http.StatusServiceUnavailable, http.StatusForbidden}, 2, false},
		{"lost, then 403", []int{answerLost, http.StatusForbidden}, 2, false},
		{"500 at each attempt", []int{http.StatusInternalServerError}, 3, false},
		{"lost, then stored", []int{answerLost, http.StatusOK}, 2, false},
		{"the dial refused at each attempt", []int{answerDialRefused}, 3, true},
		{"the name unresolved", []int{answerNoSuchHost}, 1, true},
		{"the dial refused, then 403", []int{answerDialRefused, http.StatusForbidden}, 2, true},
		{"the dial refused, then lost", []int{answerDialRefused, answerLost}, 3, false},
		{"lost, then the dial refused", []int{answerLost, answerDialRefused}, 3, false},
		{"the body's write failed at each attempt", []int{answerBrokenPipe}, 3, false},
		{"no answer in time at each attempt", []int{answerTimedOut}, 3, false},
		{"a proxy's dial failed at each attempt", []int{answerProxyDial}, 3, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			script := &scriptedHTTP{answers: c.answers}
			var a WriteAttempts
			putObject(a.Client(scriptedClient(script)), "k")
			assert.Equal(t, c.wantSent, script.sent, "every attempt goes through the recording client")
			assert.Equal(t, c.want, a.RefusedEach("b", "k"))
		})
	}
}

// TestWriteAttempts_CountsOnlyTheObjectsPutObjects pins the #3136 review's
// second finding: every request through the recording client counted, a
// read among them, so the 404 of a conditional write's read-back after a
// 409 made a write that may yet be stored look refused. Only the attempts
// of a PutObject of the object count, each for the object it writes.
func TestWriteAttempts_CountsOnlyTheObjectsPutObjects(t *testing.T) {
	t.Run("a 409, then its read-back's 404", func(t *testing.T) {
		script := &scriptedHTTP{answers: []int{http.StatusConflict, http.StatusNotFound}}
		var a WriteAttempts
		c := a.Client(scriptedClient(script))
		putObject(c, "k")
		_, _ = c.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String("k")})
		require.Equal(t, 2, script.sent)
		assert.False(t, a.RefusedEach("b", "k"), "the read's 404 is no refusal of the write")
	})
	t.Run("a read, and a write of another key", func(t *testing.T) {
		script := &scriptedHTTP{answers: []int{http.StatusNotFound, answerLost, answerLost, answerLost, http.StatusForbidden}}
		var a WriteAttempts
		c := a.Client(scriptedClient(script))
		_, _ = c.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String("b"), Key: aws.String("k")})
		putObject(c, "other")
		putObject(c, "k")
		require.Equal(t, 5, script.sent)
		assert.True(t, a.RefusedEach("b", "k"), "S3 refused the only attempt of k's write")
		assert.False(t, a.RefusedEach("b", "other"), "S3 refused no attempt of other's write")
	})
	t.Run("a client recorded twice", func(t *testing.T) {
		script := &scriptedHTTP{answers: []int{answerLost, http.StatusForbidden}}
		var a WriteAttempts
		putObject(a.Client(a.Client(scriptedClient(script))), "k")
		require.Equal(t, 2, script.sent)
		assert.False(t, a.RefusedEach("b", "k"), "each attempt is counted for the object it writes")
	})
}

// TestWriteAttempts_NothingSent: a write that sent nothing stored nothing;
// a nil WriteAttempts recorded nothing, so it can't tell; a nil client is
// none.
func TestWriteAttempts_NothingSent(t *testing.T) {
	var a WriteAttempts
	assert.True(t, a.RefusedEach("b", "k"), "a write that sent no request stored nothing")
	var none *WriteAttempts
	assert.False(t, none.RefusedEach("b", "k"), "nothing recorded can't say S3 refused it")
	require.Nil(t, a.Client(nil))
}
