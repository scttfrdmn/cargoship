package pipeline

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #2880 review, round 7: a write S3 refused, with an error answer to each
// attempt, stored nothing; one with any other attempt may have.

// answer is how a fake S3 answers one attempt: a status and an error code,
// or, with a zero status, a connection lost before the answer, or err, the
// HTTP client's error.
type answer struct {
	status int
	code   string
	err    error
}

var (
	denied   = answer{status: http.StatusForbidden, code: "AccessDenied"}
	expired  = answer{status: http.StatusBadRequest, code: "ExpiredToken"}
	failed   = answer{status: http.StatusInternalServerError, code: "InternalError"}
	stored   = answer{status: http.StatusOK}
	lostConn = answer{}
)

// answeringS3 is a client, recording write answers (answeringClient), of a
// fake S3 that answers each attempt in turn by answers, and the last of
// them after that, and the count of the attempts it answered.
func answeringS3(t *testing.T, answers ...answer) (*s3.Client, func() int) {
	t.Helper()
	return answeringS3With(t, nil, answers...)
}

// answeringS3With is answeringS3 of a client with set's options too.
func answeringS3With(t *testing.T, set func(*s3.Options), answers ...answer) (*s3.Client, func() int) {
	t.Helper()
	var mu sync.Mutex
	n := 0
	do := smithyhttp.ClientDoFunc(func(r *http.Request) (*http.Response, error) {
		if r.Body != nil {
			_, _ = io.Copy(io.Discard, r.Body)
		}
		mu.Lock()
		a := answers[min(n, len(answers)-1)]
		n++
		mu.Unlock()
		if a.err != nil {
			return nil, a.err
		}
		if a.status == 0 {
			return nil, &net.OpError{Op: "read", Net: "tcp", Err: errors.New("use of closed network connection")}
		}
		body := ""
		if a.code != "" {
			body = `<?xml version="1.0" encoding="UTF-8"?><Error><Code>` + a.code + `</Code><Message>cargoship-test 2880</Message></Error>`
		}
		return &http.Response{StatusCode: a.status, Status: http.StatusText(a.status), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
			Header: http.Header{"Content-Type": []string{"application/xml"}, "Etag": []string{`"e"`}},
			Body:   io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Request: r}, nil
	})
	opts := s3.Options{Region: "us-east-1", BaseEndpoint: aws.String("http://s3.test"), UsePathStyle: true,
		Credentials: aws.AnonymousCredentials{}, HTTPClient: do,
		Retryer: retry.NewStandard(func(o *retry.StandardOptions) {
			o.MaxAttempts = 3
			o.Backoff = retry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
		})}
	if set != nil {
		set(&opts)
	}
	base := s3.New(opts)
	return answeringClient(base), func() int {
		mu.Lock()
		defer mu.Unlock()
		return n
	}
}

func TestWriteAnswers_OnlyARefusalOfEveryAttemptIsRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		answers []answer
		refused bool
	}{
		"denied":                                {[]answer{denied}, true},
		"an expired token, on every attempt":    {[]answer{expired}, true},
		"a lost answer, then denied on a retry": {[]answer{lostConn, denied}, false},
		"a lost answer, then an expired token":  {[]answer{lostConn, expired}, false},
		"a lost answer on every attempt":        {[]answer{lostConn}, false},
		"a 5xx":                                 {[]answer{failed}, false},
		"a 5xx, then denied on a retry":         {[]answer{failed, denied}, false},
		"stored":                                {[]answer{stored}, false},
	} {
		t.Run(name, func(t *testing.T) {
			var a writeAnswers
			client, attempts := answeringS3(t, tc.answers...)
			_, _ = client.PutObject(withWriteAnswers(context.Background(), &a),
				&s3.PutObjectInput{Bucket: aws.String("b"), Key: aws.String("k"), Body: bytes.NewReader([]byte("x"))})
			require.GreaterOrEqual(t, attempts(), len(tc.answers), "the SDK retried")
			assert.Equal(t, tc.refused, a.storesNothing())
		})
	}
	t.Run("a multipart upload whose parts are denied", func(t *testing.T) {
		var a writeAnswers
		ctx := withWriteAnswers(context.Background(), &a)
		create, _ := answeringS3(t, stored)
		_, err := create.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("b"), Key: aws.String("k")})
		require.NoError(t, err)
		assert.True(t, a.storesNothing(), "a create stores no data")
		deny, _ := answeringS3(t, denied)
		_, _ = deny.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("b"), Key: aws.String("k"),
			UploadId: aws.String("u"), PartNumber: aws.Int32(1), Body: bytes.NewReader([]byte("x"))})
		assert.True(t, a.storesNothing())
		lose, _ := answeringS3(t, lostConn)
		_, _ = lose.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("b"), Key: aws.String("k"),
			UploadId: aws.String("u"), PartNumber: aws.Int32(2), Body: bytes.NewReader([]byte("x"))})
		assert.False(t, a.storesNothing(), "a part whose answer was lost may be stored")
	})
	t.Run("nothing recorded", func(t *testing.T) {
		// #2880 review, round 8: a run that made no call that may send a
		// write sent none; one that made a call whose writes weren't
		// recorded may have sent one.
		var a writeAnswers
		assert.True(t, a.storesNothing(), "no call was made")
		a.call()
		assert.False(t, a.storesNothing(), "a call no write of which was recorded")
		var none *writeAnswers
		assert.False(t, none.storesNothing())
		deny, _ := answeringS3(t, denied)
		_, _ = deny.PutObject(context.Background(),
			&s3.PutObjectInput{Bucket: aws.String("b"), Key: aws.String("k"), Body: bytes.NewReader([]byte("x"))})
	})
}

// #2880 review, round 8: a write that never went out stored nothing: one
// whose credentials couldn't be had, one that failed before its request was
// sent, and one whose connection was never made. One whose connection was
// made may have been sent.
var (
	dialRefused = answer{err: &url.Error{Op: "Put", URL: "http://s3.test/b/k", Err: &net.OpError{Op: "dial", Net: "tcp",
		Err: errors.New("connect: connection refused")}}}
	unresolved = answer{err: &url.Error{Op: "Put", URL: "http://s3.test/b/k", Err: &net.OpError{Op: "dial", Net: "tcp",
		Err: &net.DNSError{Err: "no such host", Name: "s3.test", IsNotFound: true}}}}
	proxyRefused = answer{err: &url.Error{Op: "Put", URL: "http://s3.test/b/k", Err: &net.OpError{Op: "proxyconnect", Net: "tcp",
		Err: errors.New("connect: connection refused")}}}
	reset = answer{err: &url.Error{Op: "Put", URL: "http://s3.test/b/k", Err: &net.OpError{Op: "write", Net: "tcp",
		Err: errors.New("connection reset by peer")}}}
)

// noCredentials has a client's credentials fail, as an expired SSO session's.
func noCredentials(o *s3.Options) {
	o.Credentials = aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		return aws.Credentials{}, errors.New("cargoship-test 2880: the SSO session has expired")
	})
}

// failBeforeSend has each attempt fail at the end of the finalize step,
// after the attempt is recorded and before its request is sent.
func failBeforeSend(o *s3.Options) {
	o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
		return st.Finalize.Add(middleware.FinalizeMiddlewareFunc("CargoShipTestFailBeforeSend",
			func(context.Context, middleware.FinalizeInput, middleware.FinalizeHandler) (middleware.FinalizeOutput,
				middleware.Metadata, error) {
				return middleware.FinalizeOutput{}, middleware.Metadata{}, errors.New("cargoship-test 2880: compute checksum: input/output error")
			}), middleware.After)
	})
}

func TestWriteAnswers_AWriteThatNeverWentOutStoresNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		set     func(*s3.Options)
		answers []answer
		unsent  bool // whether no attempt reached the fake S3
		nothing bool
	}{
		"its credentials couldn't be had":       {set: noCredentials, answers: []answer{stored}, unsent: true, nothing: true},
		"a failure before its request was sent": {set: failBeforeSend, answers: []answer{stored}, unsent: true, nothing: true},
		"a dial refused on every attempt":       {answers: []answer{dialRefused}, nothing: true},
		"a name that didn't resolve":            {answers: []answer{unresolved}, nothing: true},
		"a dial refused, then denied":           {answers: []answer{dialRefused, denied}, nothing: true},
		"a dial refused, then a lost answer":    {answers: []answer{dialRefused, lostConn}},
		"a lost answer, then a dial refused":    {answers: []answer{lostConn, dialRefused}},
		"a dial refused, then stored":           {answers: []answer{dialRefused, stored}},
		"a proxy's CONNECT refused":             {answers: []answer{proxyRefused}},
		"a connection reset as it was sent":     {answers: []answer{reset}},
	} {
		t.Run(name, func(t *testing.T) {
			var a writeAnswers
			client, attempts := answeringS3With(t, tc.set, tc.answers...)
			a.call()
			_, _ = client.PutObject(withWriteAnswers(context.Background(), &a),
				&s3.PutObjectInput{Bucket: aws.String("b"), Key: aws.String("k"), Body: bytes.NewReader([]byte("x"))})
			if tc.unsent {
				require.Zero(t, attempts(), "no request was sent")
			} else {
				require.GreaterOrEqual(t, attempts(), len(tc.answers), "the SDK retried")
			}
			assert.Equal(t, tc.nothing, a.storesNothing())
		})
	}
	t.Run("a call whose writes weren't recorded", func(t *testing.T) {
		var a writeAnswers
		a.call()
		plain := s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String("http://s3.test"), UsePathStyle: true,
			Credentials: aws.AnonymousCredentials{}, RetryMaxAttempts: 1,
			HTTPClient: smithyhttp.ClientDoFunc(func(*http.Request) (*http.Response, error) { return nil, dialRefused.err })})
		_, err := plain.PutObject(withWriteAnswers(context.Background(), &a),
			&s3.PutObjectInput{Bucket: aws.String("b"), Key: aws.String("k"), Body: bytes.NewReader([]byte("x"))})
		require.Error(t, err)
		assert.False(t, a.storesNothing(), "a client that doesn't record its writes may have sent one")
	})
}

// #2880 review, round 8: an attempt whose answer was lost may be stored
// after a later one was answered as stored, and after a listing and delete.
func TestWriteAnswers_AnAnswerLostIsLostThoughARetryWasStored(t *testing.T) {
	for name, tc := range map[string]struct {
		answers []answer
		lost    bool
	}{
		"a lost answer, then stored":      {[]answer{lostConn, stored}, true},
		"a lost answer, then denied":      {[]answer{lostConn, denied}, true},
		"a connection reset, then stored": {[]answer{reset, stored}, true},
		"stored":                          {[]answer{stored}, false},
		"a 5xx, then stored":              {[]answer{failed, stored}, false},
		"a dial refused, then stored":     {[]answer{dialRefused, stored}, false},
		"denied":                          {[]answer{denied}, false},
	} {
		t.Run(name, func(t *testing.T) {
			var a writeAnswers
			client, attempts := answeringS3(t, tc.answers...)
			a.call()
			_, _ = client.PutObject(withWriteAnswers(context.Background(), &a),
				&s3.PutObjectInput{Bucket: aws.String("b"), Key: aws.String("k"), Body: bytes.NewReader([]byte("x"))})
			require.GreaterOrEqual(t, attempts(), len(tc.answers), "the SDK retried")
			assert.Equal(t, tc.lost, a.lostAny())
		})
	}
	var none *writeAnswers
	assert.False(t, none.lostAny())
}
