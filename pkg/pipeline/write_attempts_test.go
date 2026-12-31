package pipeline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scriptedHTTP answers the requests sent to it with statuses, in turn; a 0
// is a request whose answer was lost.
type scriptedHTTP struct {
	mu       sync.Mutex
	statuses []int
	sent     int
}

func (s *scriptedHTTP) Do(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	status := s.statuses[min(s.sent, len(s.statuses)-1)]
	s.sent++
	if status == 0 {
		return nil, errors.New("read tcp: connection reset by peer (cargoship-test #3136)")
	}
	body := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>Code%d</Code><Message>cargoship-test #3136</Message></Error>`, status)
	if status == http.StatusOK {
		body = ""
	}
	return &http.Response{
		StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header: http.Header{"Content-Type": []string{"application/xml"}},
		Body:   io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)),
		Request: r, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
	}, nil
}

// TestWriteAttempts pins #3136's count: a write S3 refused at each attempt
// stored nothing, and can store nothing later; any attempt it didn't refuse,
// whose answer was lost or was a 5xx, may yet be stored, whatever the
// attempts after it got. 501 NotImplemented is a refusal (#3138). Each
// attempt of a PutObject through the recording client counts, its retries
// included.
func TestWriteAttempts(t *testing.T) {
	for _, c := range []struct {
		name     string
		statuses []int // S3's answer to each attempt; 0 for a lost one
		wantSent int
		want     bool
	}{
		{"403", []int{http.StatusForbidden}, 1, true},
		{"a retried 400 at each attempt", []int{http.StatusBadRequest}, 3, true},
		{"501", []int{http.StatusNotImplemented}, 1, true},
		{"412", []int{http.StatusPreconditionFailed}, 1, true},
		{"lost at each attempt", []int{0}, 3, false},
		{"503, then 403", []int{http.StatusServiceUnavailable, http.StatusForbidden}, 2, false},
		{"lost, then 403", []int{0, http.StatusForbidden}, 2, false},
		{"500 at each attempt", []int{http.StatusInternalServerError}, 3, false},
		{"lost, then stored", []int{0, http.StatusOK}, 2, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			script := &scriptedHTTP{statuses: c.statuses}
			client := s3.New(s3.Options{
				Region: "us-east-1", BaseEndpoint: aws.String("http://127.0.0.1:1"), UsePathStyle: true,
				Credentials: aws.AnonymousCredentials{}, HTTPClient: script,
				Retryer: retry.NewStandard(func(o *retry.StandardOptions) {
					o.MaxAttempts = 3
					o.Backoff = retry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
					o.Retryables = append(o.Retryables, retry.RetryableErrorCode{Codes: map[string]struct{}{"Code400": {}}})
				}),
			})
			var a WriteAttempts
			_, _ = a.Client(client).PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String("b"),
				Key: aws.String("k"), Body: bytes.NewReader([]byte("cargoship-test #3136"))})
			assert.Equal(t, c.wantSent, script.sent, "every attempt goes through the recording client")
			assert.Equal(t, c.want, a.RefusedEach())
		})
	}
}

// TestWriteAttempts_NothingSent: a write that sent nothing stored nothing;
// a nil WriteAttempts recorded nothing, so it can't tell; a nil client is
// none.
func TestWriteAttempts_NothingSent(t *testing.T) {
	var a WriteAttempts
	assert.True(t, a.RefusedEach(), "a write that sent no request stored nothing")
	var none *WriteAttempts
	assert.False(t, none.RefusedEach(), "nothing recorded can't say S3 refused it")
	require.Nil(t, a.Client(nil))
}
