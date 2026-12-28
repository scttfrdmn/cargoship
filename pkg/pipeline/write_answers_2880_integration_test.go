//go:build integration

package pipeline

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #2880 review, round 8: a run whose writes never went out stored nothing,
// and one whose write's answer was lost before a retry was answered as
// stored may have S3 store that write after its cleanup's listing and
// delete.

// dataWritePut reports whether r is a PUT of a chunk or a direct file: one
// under an upload's own uploads/<id>/ that isn't a manifest.
func dataWritePut(r *http.Request) bool {
	return r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/uploads/") && !strings.Contains(r.URL.Path, "manifest")
}

// finalManifestPut reports whether r is a PUT of a final manifest.
func finalManifestPut(r *http.Request) bool {
	return r.Method == http.MethodPut && (strings.HasSuffix(r.URL.Path, "/manifest.json") ||
		strings.HasSuffix(r.URL.Path, "/manifest.json.gz"))
}

// undialed fails every chunk or direct-file PUT as a dial that was refused,
// with nothing sent, and passes everything else through.
type undialed struct {
	next http.RoundTripper
	mu   sync.Mutex
	puts int
}

func (u *undialed) RoundTrip(r *http.Request) (*http.Response, error) {
	if !dataWritePut(r) {
		return u.next.RoundTrip(r)
	}
	u.mu.Lock()
	u.puts++
	u.mu.Unlock()
	if r.Body != nil {
		_ = r.Body.Close()
	}
	return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("cargoship-test 2880: connect: connection refused")}
}

// loseFirstAnswer passes the first PUT of each chunk or direct file through
// and loses its answer, then passes its retries through; and answers every
// final manifest PUT with AccessDenied, so the run fails once it has stored
// its data.
type loseFirstAnswer struct {
	next   http.RoundTripper
	mu     sync.Mutex
	puts   map[string]int
	stored int
}

func (l *loseFirstAnswer) RoundTrip(r *http.Request) (*http.Response, error) {
	if finalManifestPut(r) {
		if r.Body != nil {
			_, _ = io.Copy(io.Discard, r.Body)
			_ = r.Body.Close()
		}
		body := `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>cargoship-test 2880</Message></Error>`
		return &http.Response{StatusCode: http.StatusForbidden, Status: "403 Forbidden",
			Header: http.Header{"Content-Type": []string{"application/xml"}},
			Body:   io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)),
			Request: r, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1}, nil
	}
	if !dataWritePut(r) {
		return l.next.RoundTrip(r)
	}
	l.mu.Lock()
	l.puts[r.URL.Path]++
	first := l.puts[r.URL.Path] == 1
	l.mu.Unlock()
	resp, err := l.next.RoundTrip(r)
	if !first || err != nil {
		return resp, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		l.mu.Lock()
		l.stored++
		l.mu.Unlock()
	}
	return nil, &net.OpError{Op: "read", Net: "tcp", Err: errors.New("cargoship-test 2880: connection reset by peer")}
}

// modes2880 are the upload modes a run's writes are judged in.
var modes2880 = map[string]func(*PipelineConfig){
	"direct": func(cfg *PipelineConfig) {
		KeepDirectUpload(cfg)
		cfg.EnableDirectUpload = true
	},
	"chunked": RequireChunkedUpload,
}

func TestUpload_ARunWhoseWritesNeverWentOutStoredNothing(t *testing.T) {
	for mode, set := range modes2880 {
		t.Run(mode, func(t *testing.T) {
			rt := &undialed{next: http.DefaultTransport}
			client, bucket, region := skipped1766(t, rt)
			src := t.TempDir()
			writePrefixedFiles(t, src, "n", 2, 4*1024)
			prefix := fmt.Sprintf("never-sent-2880-%s-%d", mode, time.Now().UnixNano())
			result := upload1766(t, client, bucket, region, prefix, src, set, nil, nil)
			require.False(t, result.Success)
			rt.mu.Lock()
			puts := rt.puts
			rt.mu.Unlock()
			require.Positive(t, puts, "the run tried to send its data")
			assert.False(t, result.StoredData)
			assert.False(t, result.SentUnanswered, "no write's connection was made, so none was sent")
		})
	}
}

func TestUpload_AnAnswerLostBeforeAStoredRetryMayStoreAfterTheCleanup(t *testing.T) {
	for mode, set := range modes2880 {
		t.Run(mode, func(t *testing.T) {
			rt := &loseFirstAnswer{next: http.DefaultTransport, puts: map[string]int{}}
			client, bucket, region := skipped1766(t, rt)
			src := t.TempDir()
			writePrefixedFiles(t, src, "l", 2, 4*1024)
			prefix := fmt.Sprintf("lost-then-stored-2880-%s-%d", mode, time.Now().UnixNano())
			result := upload1766(t, client, bucket, region, prefix, src, set, nil, nil)
			require.False(t, result.Success, "the final manifest was refused")
			rt.mu.Lock()
			stored := rt.stored
			rt.mu.Unlock()
			require.Positive(t, stored, "S3 stored a write whose answer was lost")
			assert.True(t, result.StoredData)
			assert.True(t, result.SentUnanswered, "the write whose answer was lost may be stored after the cleanup")
			assert.False(t, result.Cleaned, "so S3 may hold data of the run after it")
		})
	}
}

// A direct file whose PUT is never sent, as one that grew past what one PUT
// can write once the scan read it, is one the run sent nothing of: putFile
// fails before its PutObject.
func TestUpload_ADirectFileWhosePutWasNeverSentStoredNothing(t *testing.T) {
	var puts sync.Map
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if dataWritePut(r) {
			puts.Store(r.URL.Path, true)
		}
		return http.DefaultTransport.RoundTrip(r)
	})
	client, bucket, region := skipped1766(t, rt)
	src := t.TempDir()
	writePrefixedFiles(t, src, "g", 1, 4*1024)
	grown := filepath.Join(src, "g00000.dat")
	visited := func(p string) {
		// On the walk's goroutine: assert, not require (#1834). Sparse, so
		// it takes no disk.
		if p == grown {
			assert.NoError(t, os.Truncate(p, MaxSinglePutSize+1))
		}
	}
	prefix := fmt.Sprintf("never-put-2880-%d", time.Now().UnixNano())
	result := upload1766(t, client, bucket, region, prefix, src, modes2880["direct"], visited, nil)
	require.False(t, result.Success)
	n := 0
	puts.Range(func(any, any) bool { n++; return true })
	require.Zero(t, n, "no PUT of the file was sent")
	assert.False(t, result.StoredData)
	assert.False(t, result.SentUnanswered, "the run sent nothing of the file")
}

// roundTripFunc is an http.RoundTripper of a func.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
