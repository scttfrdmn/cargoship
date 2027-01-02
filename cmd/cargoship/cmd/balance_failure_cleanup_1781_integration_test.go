//go:build integration

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// balanceFaults fails chosen requests of a balance: the Nth write of a new
// chunk, the write of the updated manifest, or every delete of a new chunk.
type balanceFaults struct {
	next http.RoundTripper

	failChunkPut int    // fail the Nth write of a new chunk (1-based); 0 fails none
	loseChunkPut int    // store the Nth write of a new chunk, and lose its response
	manifestKey  string // the manifest's key, for the manifest faults
	failManifest bool   // fail its write, which stores nothing
	loseManifest bool   // store it, and lose the response, as a reset connection does
	failReadBack bool   // fail every read of a manifest
	// manifestReplies answer the manifest's writes in turn, storing nothing: 0
	// resets the connection, and a status is S3's reply. Writes after the last
	// are sent on.
	manifestReplies []int
	missingReadBack bool // answer every read of a manifest with 404
	failDeletes     bool // fail every delete of a new chunk
	// noReadETag has the read the balance plans from give no ETag, as a
	// store that gives none does (#1852), so its manifest write is a plain
	// one (the #3177 review, round 3, 1).
	noReadETag bool

	// afterChunkPut is called after the Nth new chunk is stored, with N.
	afterChunkPut func(n int)
	// afterLostManifest is called once loseManifest has stored the manifest,
	// before its response is lost.
	afterLostManifest func()

	mu      sync.Mutex
	stored  []string // the new chunks written
	failed  []string // the new chunk writes failed
	deletes int      // the deletes of new chunks sent
}

var errInjected = errors.New("read tcp: connection reset by peer (cargoship-test #1781)")

// s3Reply is S3's error reply to r: status, with code.
func s3Reply(r *http.Request, status int, code string) *http.Response {
	if r.Body != nil {
		_ = r.Body.Close()
	}
	body := `<?xml version="1.0" encoding="UTF-8"?><Error><Code>` + code + `</Code><Message>cargoship-test #1791</Message></Error>`
	if r.Method == http.MethodHead {
		body = ""
	}
	return &http.Response{
		StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header:        http.Header{"Content-Type": {"application/xml"}},
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       r,
	}
}

// s3Codes are the error codes s3Reply answers with.
var s3Codes = map[int]string{
	http.StatusForbidden: "AccessDenied", http.StatusNotFound: "NoSuchKey",
	http.StatusServiceUnavailable: "ServiceUnavailable", http.StatusInternalServerError: "InternalError",
}

func (f *balanceFaults) RoundTrip(r *http.Request) (*http.Response, error) {
	newChunk := strings.Contains(r.URL.Path, "/chunk-rebalance-")
	manifestRead := (r.Method == http.MethodGet || r.Method == http.MethodHead) && strings.Contains(r.URL.Path, "/manifest")
	switch {
	case r.Method == http.MethodPut && newChunk:
		f.mu.Lock()
		n := len(f.stored) + len(f.failed) + 1
		fail := n == f.failChunkPut
		if fail {
			f.failed = append(f.failed, r.URL.Path)
		}
		f.mu.Unlock()
		if fail {
			return nil, errInjected
		}
		resp, err := f.next.RoundTrip(r)
		if err != nil || resp.StatusCode != http.StatusOK {
			return resp, err
		}
		f.mu.Lock()
		f.stored = append(f.stored, r.URL.Path)
		stored := len(f.stored)
		f.mu.Unlock()
		if f.afterChunkPut != nil {
			f.afterChunkPut(stored)
		}
		if n == f.loseChunkPut {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			return nil, errInjected
		}
		return resp, nil
	case r.Method == http.MethodDelete && newChunk:
		f.mu.Lock()
		f.deletes++
		f.mu.Unlock()
		if f.failDeletes {
			return nil, errInjected
		}
	case manifestRead && f.failReadBack:
		return nil, errInjected
	case manifestRead && f.missingReadBack:
		return s3Reply(r, http.StatusNotFound, s3Codes[http.StatusNotFound]), nil
	case r.Method == http.MethodPut && f.manifestKey != "" && strings.HasSuffix(r.URL.Path, "/"+f.manifestKey):
		f.mu.Lock()
		reply := -1
		if len(f.manifestReplies) > 0 {
			reply, f.manifestReplies = f.manifestReplies[0], f.manifestReplies[1:]
		}
		f.mu.Unlock()
		switch {
		case reply == 0, f.failManifest:
			return nil, errInjected
		case reply > 0:
			return s3Reply(r, reply, s3Codes[reply]), nil
		}
		if f.loseManifest {
			resp, err := f.next.RoundTrip(r)
			if err != nil {
				return nil, err
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if f.afterLostManifest != nil {
				f.afterLostManifest()
			}
			return nil, errInjected
		}
	}
	return f.next.RoundTrip(r)
}

// rebalanceThrough runs balance --execute's rebalance of the upload at prefix
// and id through f, with no retries, so each fault is the request's only
// attempt. It returns what the rebalance printed.
func (e *uploadEmulator) rebalanceThrough(t *testing.T, f *balanceFaults, prefix, id string) (string, error) {
	t.Helper()
	return e.rebalanceWith(t, context.Background(), f, prefix, id, 1)
}

// rebalanceWith is rebalanceThrough on ctx, with attempts attempts at each
// request.
func (e *uploadEmulator) rebalanceWith(t *testing.T, ctx context.Context, f *balanceFaults, prefix, id string, attempts int) (string, error) {
	t.Helper()
	if f.next == nil {
		f.next = http.DefaultTransport
	}
	client := s3.New(e.s3.Options(), func(o *s3.Options) {
		o.HTTPClient = &http.Client{Transport: f}
		o.RetryMaxAttempts = attempts
	})
	m, src, err := readBalanceManifest(context.Background(), e.s3, e.kms, e.bucket, prefix, id)
	require.NoError(t, err)
	if f.noReadETag {
		src.ETag = ""
	}

	threshold, yes, tag := balanceThreshold, balanceYes, balanceTagChunks
	t.Cleanup(func() { balanceThreshold, balanceYes, balanceTagChunks = threshold, yes, tag })
	balanceThreshold, balanceYes, balanceTagChunks = 2.0, true, false

	var out strings.Builder
	c := &cobra.Command{}
	c.SetIn(fileInput(t, ""))
	c.SetOut(&out)
	c.SetErr(&out)
	err = runRebalancing(ctx, c, m, src, client, e.kms, e.bucket, prefix, id, false, nil, nil)
	return out.String(), err
}

// requireChunksStored fails t unless every chunk the stored manifest of the
// upload at prefix and id names exists, and the manifest validates.
func (e *uploadEmulator) requireChunksStored(t *testing.T, prefix, id string) {
	t.Helper()
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	v := manifest.NewValidator(m).Validate()
	assert.True(t, v.Valid, "validation errors: %v", v.Errors)
	after := e.keys(t, prefix)
	for _, c := range m.Chunks {
		assert.Contains(t, after, manifest.ResolveObjectKey(m.Prefix, m.Bucket, c.S3Key), "a chunk the manifest names must exist")
	}
}

// assertKeptChunksWayOn checks the way on err, the error of a balance that
// kept its new chunks since its manifest write may yet be stored, says
// (#3160): it said to delete them if the manifest named none, and a
// manifest stored after that named what the delete removed. It says not
// to, and to run balance again.
func assertKeptChunksWayOn(t *testing.T, err error) {
	t.Helper()
	assert.ErrorContains(t, err, "Don't delete them: S3 may have stored this write, or may still store it")
	assert.ErrorContains(t, err, "Run balance again")
	assert.NotContains(t, err.Error(), "delete them,")
	assert.NotContains(t, err.Error(), "names none of them")
}

// unnamedChunks returns the chunk objects under prefix that the stored
// manifest of the upload at prefix and id doesn't name: billed, with nothing
// to restore them by.
func (e *uploadEmulator) unnamedChunks(t *testing.T, prefix, id string) []string {
	t.Helper()
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	named := make(map[string]bool, len(m.Chunks))
	for _, c := range m.Chunks {
		named[manifest.ResolveObjectKey(m.Prefix, m.Bucket, c.S3Key)] = true
	}
	var unnamed []string
	for _, key := range e.keys(t, prefix) {
		if strings.Contains(key, "/shard-") && !named[key] {
			unnamed = append(unnamed, key)
		}
	}
	return unnamed
}

// object returns the bytes stored at key.
func (e *uploadEmulator) object(t *testing.T, key string) []byte {
	t.Helper()
	out, err := e.s3.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	require.NoError(t, err)
	defer func() { _ = out.Body.Close() }()
	b, err := io.ReadAll(out.Body)
	require.NoError(t, err)
	return b
}

// manifestBody is the stored body of upload id's manifest under prefix.
func (e *uploadEmulator) manifestBody(t *testing.T, prefix, id string) []byte {
	t.Helper()
	return e.object(t, manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ))
}

// requireStored requires key to be stored in e's bucket.
func (e *uploadEmulator) requireStored(t *testing.T, key, msg string) {
	t.Helper()
	_, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	require.NoError(t, err, msg)
}

// TestBalanceExecute_FailureDeletesTheNewChunks pins #1781: a balance that
// failed after writing new chunks left them, billed, with nothing naming
// them: a later new chunk's write failing, or the updated manifest's. They
// are deleted now, and the previous manifest, and every object it names,
// stays as it was. A new chunk that can't be deleted is named in the error.
//
// The #1791 review adds a chunk S3 stored though its response was lost,
// which is deleted too, since its key is recorded before the write; and a
// manifest that is gone when it is read back. A manifest write is undone
// only when S3 refused it (TestBalanceExecute_UnansweredManifestWriteKeepsTheNewChunks).
func TestBalanceExecute_FailureDeletesTheNewChunks(t *testing.T) {
	forbidden := []int{http.StatusForbidden}
	for _, tc := range []struct {
		name                       string
		failChunkPut, loseChunkPut int
		replies                    []int
		missing, failDeletes       bool
	}{
		{name: "the second new chunk's write fails", failChunkPut: 2},
		{name: "the second new chunk is stored, and its response lost", loseChunkPut: 2, failChunkPut: 3},
		{name: "S3 refuses the manifest's write", replies: forbidden},
		{name: "S3 refuses the manifest's write, and reading it back finds none", replies: forbidden, missing: true},
		{name: "the second new chunk's write fails, and so does each delete", failChunkPut: 2, failDeletes: true},
		{name: "S3 refuses the manifest's write, and each delete fails", replies: forbidden, failDeletes: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix, id := balanceUpload(t, e, "undo", 300, 16*1024, 8, "STANDARD")
			manifestKey := manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)
			before, manifestBefore := e.keys(t, prefix), e.object(t, manifestKey)

			f := &balanceFaults{manifestKey: manifestKey, failChunkPut: tc.failChunkPut, loseChunkPut: tc.loseChunkPut,
				manifestReplies: slices.Clone(tc.replies), missingReadBack: tc.missing, failDeletes: tc.failDeletes}
			out, err := e.rebalanceThrough(t, f, prefix, id)
			require.Error(t, err, out)
			t.Logf("error: %v", err)
			require.NotEmpty(t, f.stored, "the balance must have written a new chunk before it failed")

			assert.Equal(t, manifestBefore, e.object(t, manifestKey), "the previous manifest must stay as it was")
			after := e.keys(t, prefix)
			for _, key := range before {
				assert.Contains(t, after, key, "an object the previous manifest names must stay")
			}
			if !f.failDeletes {
				assert.Empty(t, rebalanceChunks(after), "the new chunks must be deleted")
				assert.Equal(t, before, after)
				return
			}
			left := rebalanceChunks(after)
			require.NotEmpty(t, left)
			for _, key := range left {
				assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+key, "a new chunk left in place must be named")
			}
			assert.Contains(t, err.Error(), "couldn't delete")
		})
	}
}

// TestBalanceExecute_UnansweredManifestWriteKeepsTheNewChunks pins the #1791
// review's N2: a manifest write S3 didn't answer, or answered with a 5xx, may
// still be stored after it is read back, and name the new chunks, so they
// stay and the error names them. So does one whose retry S3 refused, since
// the first attempt may be the one stored. Only a write S3 refused at every
// attempt is undone.
func TestBalanceExecute_UnansweredManifestWriteKeepsTheNewChunks(t *testing.T) {
	for _, tc := range []struct {
		name     string
		replies  []int
		missing  bool
		attempts int
	}{
		{name: "the connection resets", replies: []int{0}, attempts: 1},
		{name: "S3 answers 503", replies: []int{http.StatusServiceUnavailable}, attempts: 1},
		{name: "the connection resets, and reading it back finds none", replies: []int{0}, missing: true, attempts: 1},
		{name: "the connection resets, and S3 refuses the retry", replies: []int{0, http.StatusForbidden}, attempts: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix, id := balanceUpload(t, e, "unanswered", 300, 16*1024, 8, "STANDARD")
			manifestKey := manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)
			manifestBefore := e.object(t, manifestKey)

			f := &balanceFaults{manifestKey: manifestKey, manifestReplies: tc.replies, missingReadBack: tc.missing}
			out, err := e.rebalanceWith(t, context.Background(), f, prefix, id, tc.attempts)
			require.Error(t, err, out)
			t.Logf("error: %v", err)
			assert.Zero(t, f.deletes, "no new chunk may be deleted")
			assert.Equal(t, manifestBefore, e.object(t, manifestKey))

			left := rebalanceChunks(e.keys(t, prefix))
			require.Len(t, left, len(f.stored))
			for _, key := range left {
				assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+key, "a new chunk kept must be named")
			}
			assert.Contains(t, err.Error(), "are kept")
			assertKeptChunksWayOn(t, err)

			// #3160: and the way on it says: a balance again rebalances the
			// upload from the manifest stored.
			out, err = e.rebalanceThrough(t, &balanceFaults{}, prefix, id)
			require.NoError(t, err, out)
			e.requireChunksStored(t, prefix, id)
		})
	}
}

// TestBalanceExecute_InterruptedRebalanceCleansUp pins the #1791 review's N3
// and p2: a balance interrupted while it writes its new chunks deletes them,
// on a context the interrupt doesn't reach.
func TestBalanceExecute_InterruptedRebalanceCleansUp(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, id := balanceUpload(t, e, "interrupt", 300, 16*1024, 8, "STANDARD")
	manifestKey := manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)
	before, manifestBefore := e.keys(t, prefix), e.object(t, manifestKey)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &balanceFaults{manifestKey: manifestKey, afterChunkPut: func(n int) {
		if n == 2 {
			cancel()
		}
	}}
	out, err := e.rebalanceWith(t, ctx, f, prefix, id, 1)
	require.Error(t, err, out)
	t.Logf("error: %v", err)
	require.ErrorIs(t, err, context.Canceled)
	assert.Contains(t, err.Error(), "the new chunks it wrote are deleted")
	assert.Equal(t, manifestBefore, e.object(t, manifestKey))
	assert.Equal(t, before, e.keys(t, prefix), "every new chunk must be deleted, and nothing else")
}

// TestBalanceExecute_InterruptedAtTheManifestWriteSettles pins the rest of
// the #1791 review's N3: a balance interrupted as S3 stores its manifest and
// the response is lost reads the manifest back on a context the interrupt
// doesn't reach. It finds the new chunks named, and deletes none of them. Read
// on the interrupted context, the manifest couldn't be read, and the balance
// failed, keeping chunks the stored manifest already names.
func TestBalanceExecute_InterruptedAtTheManifestWriteSettles(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, id := balanceUpload(t, e, "interrupt-manifest", 300, 16*1024, 8, "STANDARD")
	manifestKey := manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &balanceFaults{manifestKey: manifestKey, loseManifest: true, afterLostManifest: cancel}
	out, err := e.rebalanceWith(t, ctx, f, prefix, id, 1)
	t.Logf("error: %v", err)
	assert.Contains(t, out, "the response to its write was lost", "the stored manifest must be read back")
	assert.Zero(t, f.deletes, "no new chunk may be deleted")
	e.requireChunksStored(t, prefix, id)
}

// TestBalanceExecute_OverlappingRunsKeepEachOthersChunks pins the #1791
// review's I1: two balances of one upload, as overlapping cron runs or a
// retry while the first run goes on make, numbered their new chunks alike
// and so wrote the same keys. When one failed, its cleanup deleted chunks
// the other's stored manifest names. Each run's keys are its own now.
func TestBalanceExecute_OverlappingRunsKeepEachOthersChunks(t *testing.T) {
	t.Run("another run completes between this run's writes, and this one fails", func(t *testing.T) {
		e := newUploadEmulator(t)
		prefix, id := balanceUpload(t, e, "overlap-a", 300, 16*1024, 8, "STANDARD")
		manifestKey := manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)
		var otherOut string
		var otherErr error
		f := &balanceFaults{manifestKey: manifestKey, failChunkPut: 2, afterChunkPut: func(n int) {
			if n == 1 {
				otherOut, otherErr = e.rebalanceThrough(t, &balanceFaults{manifestKey: manifestKey}, prefix, id)
			}
		}}
		out, err := e.rebalanceThrough(t, f, prefix, id)
		require.Error(t, err, out)
		require.NoError(t, otherErr, otherOut)
		e.requireChunksStored(t, prefix, id)
	})
	t.Run("this run completes, and another fails between its writes", func(t *testing.T) {
		e := newUploadEmulator(t)
		prefix, id := balanceUpload(t, e, "overlap-b", 300, 16*1024, 8, "STANDARD")
		manifestKey := manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)
		var otherOut string
		var otherErr error
		f := &balanceFaults{manifestKey: manifestKey, afterChunkPut: func(n int) {
			if n == 1 {
				otherOut, otherErr = e.rebalanceThrough(t, &balanceFaults{manifestKey: manifestKey, failChunkPut: 1}, prefix, id)
			}
		}}
		out, err := e.rebalanceThrough(t, f, prefix, id)
		require.NoError(t, err, out)
		require.Error(t, otherErr, otherOut)
		e.requireChunksStored(t, prefix, id)
	})
	// The #1791 review round 2's I1: both runs succeeded, and the manifest
	// stored last named only its own run's new chunks, so the other run's
	// were left, billed, named by nothing, and nothing said so. Each run now
	// stores its manifest only if it is the one the run read, so this run,
	// whose manifest the other changed, is refused, deletes its own new
	// chunks and fails.
	t.Run("another run completes between this run's writes, and both would succeed", func(t *testing.T) {
		e := newUploadEmulator(t)
		prefix, id := balanceUpload(t, e, "overlap-c", 300, 16*1024, 8, "STANDARD")
		manifestKey := manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)
		var otherOut string
		var otherErr error
		f := &balanceFaults{manifestKey: manifestKey, afterChunkPut: func(n int) {
			if n == 1 {
				otherOut, otherErr = e.rebalanceThrough(t, &balanceFaults{manifestKey: manifestKey}, prefix, id)
			}
		}}
		out, err := e.rebalanceThrough(t, f, prefix, id)
		require.NoError(t, otherErr, otherOut)
		assert.Error(t, err, "the run whose manifest the other changed must fail:\n%s", out)
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		if err != nil {
			t.Logf("error: %v", err)
			assert.Contains(t, err.Error(), "another balance, or another writer, changed the manifest of "+id)
			assert.Contains(t, err.Error(), "Run balance again")
			assert.Contains(t, err.Error(), "the new chunks it wrote are deleted")
		}
		assert.Empty(t, e.unnamedChunks(t, prefix, id), "every chunk stored must be one the manifest names")
		e.requireChunksStored(t, prefix, id)
	})
	// And when this run's first write of its manifest got no answer: its
	// retry's 412, with a manifest that isn't this write's, shows that no
	// attempt was stored, since one still in flight fails its precondition
	// too. So its new chunks are deleted, not kept.
	t.Run("the other run completes, and this run's manifest write is retried", func(t *testing.T) {
		e := newUploadEmulator(t)
		prefix, id := balanceUpload(t, e, "overlap-d", 300, 16*1024, 8, "STANDARD")
		manifestKey := manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)
		var otherOut string
		var otherErr error
		f := &balanceFaults{manifestKey: manifestKey, manifestReplies: []int{0}, afterChunkPut: func(n int) {
			if n == 1 {
				otherOut, otherErr = e.rebalanceThrough(t, &balanceFaults{manifestKey: manifestKey}, prefix, id)
			}
		}}
		out, err := e.rebalanceWith(t, context.Background(), f, prefix, id, 2)
		require.NoError(t, otherErr, otherOut)
		require.Error(t, err, out)
		t.Logf("error: %v", err)
		assert.Contains(t, err.Error(), "Run balance again")
		assert.NotContains(t, err.Error(), "are kept")
		assert.Empty(t, e.unnamedChunks(t, prefix, id), "every chunk stored must be one the manifest names")
		e.requireChunksStored(t, prefix, id)
	})
}

// TestBalanceExecute_StoredManifestKeepsTheNewChunks pins the other half of
// #1781: S3 can store a manifest write whose response is lost, and then the
// stored manifest names the new chunks. Deleting them would lose the moved
// files, so they stay, and the balance completes. Before, it failed saying
// the previous manifest was intact, though the new one was stored.
func TestBalanceExecute_StoredManifestKeepsTheNewChunks(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, id := balanceUpload(t, e, "lost", 300, 16*1024, 8, "STANDARD")
	manifestKey := manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)

	f := &balanceFaults{manifestKey: manifestKey, loseManifest: true}
	out, err := e.rebalanceThrough(t, f, prefix, id)
	require.NoError(t, err, out)
	assert.Contains(t, out, "the response to its write was lost")
	assert.Zero(t, f.deletes, "no new chunk may be deleted")
	require.NotEmpty(t, rebalanceChunks(e.keys(t, prefix)))
	e.requireChunksStored(t, prefix, id)
}

// TestBalanceExecute_UnreadableManifestKeepsTheNewChunks pins #1781's last
// case: when the manifest's write fails and it can't be read back, it may be
// stored and name the new chunks, so each stays, and the error names them.
func TestBalanceExecute_UnreadableManifestKeepsTheNewChunks(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, id := balanceUpload(t, e, "unread", 300, 16*1024, 8, "STANDARD")
	manifestKey := manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)
	manifestBefore := e.object(t, manifestKey)

	f := &balanceFaults{manifestKey: manifestKey, failManifest: true, failReadBack: true}
	out, err := e.rebalanceThrough(t, f, prefix, id)
	require.Error(t, err, out)
	t.Logf("error: %v", err)
	assert.Zero(t, f.deletes, "no new chunk may be deleted")
	assert.Equal(t, manifestBefore, e.object(t, manifestKey))

	left := rebalanceChunks(e.keys(t, prefix))
	require.Len(t, left, len(f.stored))
	for _, key := range left {
		assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+key, "a new chunk kept must be named")
	}
	assert.Contains(t, err.Error(), "are kept")
	assertKeptChunksWayOn(t, err)
}
