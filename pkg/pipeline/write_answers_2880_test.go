package pipeline

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #2880 review, round 7: a write S3 refused, with an error answer to each
// attempt, stored nothing; one with any other attempt may have.

// answer is how a fake S3 answers one attempt: a status and an error code,
// or, with a zero status, a connection lost before the answer.
type answer struct {
	status int
	code   string
}

var (
	denied   = answer{http.StatusForbidden, "AccessDenied"}
	expired  = answer{http.StatusBadRequest, "ExpiredToken"}
	failed   = answer{http.StatusInternalServerError, "InternalError"}
	stored   = answer{http.StatusOK, ""}
	lostConn = answer{}
)

// answeringS3 is a client, recording write answers (answeringClient), of a
// fake S3 that answers each attempt in turn by answers, and the last of
// them after that, and the count of the attempts it answered.
func answeringS3(t *testing.T, answers ...answer) (*s3.Client, func() int) {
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
	base := s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String("http://s3.test"), UsePathStyle: true,
		Credentials: aws.AnonymousCredentials{}, HTTPClient: do,
		Retryer: retry.NewStandard(func(o *retry.StandardOptions) {
			o.MaxAttempts = 3
			o.Backoff = retry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
		})})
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
			assert.Equal(t, tc.refused, a.refused())
		})
	}
	t.Run("a multipart upload whose parts are denied", func(t *testing.T) {
		var a writeAnswers
		ctx := withWriteAnswers(context.Background(), &a)
		create, _ := answeringS3(t, stored)
		_, err := create.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("b"), Key: aws.String("k")})
		require.NoError(t, err)
		assert.True(t, a.refused(), "a create stores no data")
		deny, _ := answeringS3(t, denied)
		_, _ = deny.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("b"), Key: aws.String("k"),
			UploadId: aws.String("u"), PartNumber: aws.Int32(1), Body: bytes.NewReader([]byte("x"))})
		assert.True(t, a.refused())
		lose, _ := answeringS3(t, lostConn)
		_, _ = lose.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("b"), Key: aws.String("k"),
			UploadId: aws.String("u"), PartNumber: aws.Int32(2), Body: bytes.NewReader([]byte("x"))})
		assert.False(t, a.refused(), "a part whose answer was lost may be stored")
	})
	t.Run("nothing recorded", func(t *testing.T) {
		var a writeAnswers
		assert.False(t, a.refused(), "no write was seen")
		var none *writeAnswers
		assert.False(t, none.refused())
		deny, _ := answeringS3(t, denied)
		_, _ = deny.PutObject(context.Background(),
			&s3.PutObjectInput{Bucket: aws.String("b"), Key: aws.String("k"), Body: bytes.NewReader([]byte("x"))})
	})
}
