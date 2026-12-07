//go:build integration

package cmd

import (
	"context"
	"errors"
	"io"
	"net/http"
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
	manifestKey  string // the manifest's key, for failManifest and loseManifest
	failManifest bool   // fail its write, which stores nothing
	loseManifest bool   // store it, and lose the response, as a reset connection does
	failReadBack bool   // fail every read of a manifest
	failDeletes  bool   // fail every delete of a new chunk

	mu      sync.Mutex
	stored  []string // the new chunks written
	failed  []string // the new chunk writes failed
	deletes int      // the deletes of new chunks sent
}

var errInjected = errors.New("read tcp: connection reset by peer (cargoship-test #1781)")

func (f *balanceFaults) RoundTrip(r *http.Request) (*http.Response, error) {
	newChunk := strings.Contains(r.URL.Path, "/chunk-rebalance-")
	switch {
	case r.Method == http.MethodPut && newChunk:
		f.mu.Lock()
		fail := len(f.stored)+len(f.failed)+1 == f.failChunkPut
		if fail {
			f.failed = append(f.failed, r.URL.Path)
		}
		f.mu.Unlock()
		if fail {
			return nil, errInjected
		}
		resp, err := f.next.RoundTrip(r)
		if err == nil && resp.StatusCode == http.StatusOK {
			f.mu.Lock()
			f.stored = append(f.stored, r.URL.Path)
			f.mu.Unlock()
		}
		return resp, err
	case r.Method == http.MethodDelete && newChunk:
		f.mu.Lock()
		f.deletes++
		f.mu.Unlock()
		if f.failDeletes {
			return nil, errInjected
		}
	case (r.Method == http.MethodGet || r.Method == http.MethodHead) && f.failReadBack && strings.Contains(r.URL.Path, "/manifest"):
		return nil, errInjected
	case r.Method == http.MethodPut && f.manifestKey != "" && strings.HasSuffix(r.URL.Path, "/"+f.manifestKey):
		if f.failManifest {
			return nil, errInjected
		}
		if f.loseManifest {
			resp, err := f.next.RoundTrip(r)
			if err != nil {
				return nil, err
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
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
	f.next = http.DefaultTransport
	client := s3.New(e.s3.Options(), func(o *s3.Options) {
		o.HTTPClient = &http.Client{Transport: f}
		o.RetryMaxAttempts = 1
	})
	ctx := context.Background()
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)

	threshold, yes, tag := balanceThreshold, balanceYes, balanceTagChunks
	t.Cleanup(func() { balanceThreshold, balanceYes, balanceTagChunks = threshold, yes, tag })
	balanceThreshold, balanceYes, balanceTagChunks = 2.0, true, false

	var out strings.Builder
	c := &cobra.Command{}
	c.SetIn(fileInput(t, ""))
	c.SetOut(&out)
	c.SetErr(&out)
	err = runRebalancing(ctx, c, m, client, e.kms, e.bucket, prefix, id, false)
	return out.String(), err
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

// TestBalanceExecute_FailureDeletesTheNewChunks pins #1781: a balance that
// failed after writing new chunks left them, billed, with nothing naming
// them: a later new chunk's write failing, or the updated manifest's. They
// are deleted now, and the previous manifest, and every object it names,
// stays as it was. A new chunk that can't be deleted is named in the error.
func TestBalanceExecute_FailureDeletesTheNewChunks(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		failChunkPut              int
		failManifest, failDeletes bool
	}{
		{"the second new chunk's write fails", 2, false, false},
		{"the manifest's write fails", 0, true, false},
		{"the second new chunk's write fails, and so does each delete", 2, false, true},
		{"the manifest's write fails, and so does each delete", 0, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix, id := balanceUpload(t, e, "undo", 300, 16*1024, 8, "STANDARD")
			manifestKey := manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)
			before, manifestBefore := e.keys(t, prefix), e.object(t, manifestKey)

			f := &balanceFaults{manifestKey: manifestKey,
				failChunkPut: tc.failChunkPut, failManifest: tc.failManifest, failDeletes: tc.failDeletes}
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

	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	v := manifest.NewValidator(m).Validate()
	assert.True(t, v.Valid, "validation errors: %v", v.Errors)
	after := e.keys(t, prefix)
	require.NotEmpty(t, rebalanceChunks(after))
	for _, c := range m.Chunks {
		assert.Contains(t, after, manifest.ResolveObjectKey(m.Prefix, m.Bucket, c.S3Key), "a chunk the manifest names must exist")
	}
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
	assert.Contains(t, err.Error(), "which are kept")
}
