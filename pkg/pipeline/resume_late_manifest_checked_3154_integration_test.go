//go:build integration

package pipeline

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// interruptAtTheFinalWrite runs upload u, whose final manifest's write gets
// no answer, so the run ends interrupted (#3136), and returns that write,
// held, for the test to land.
func (f *lostManifestFixture) interruptAtTheFinalWrite(t *testing.T, u lostManifestUpload) *heldPut {
	t.Helper()
	held := &heldPut{}
	r := f.runWith(t, u, &manifestKeyHook{next: http.DefaultTransport, key: f.manifestKey(u),
		put: func(n int, r *http.Request) (*http.Response, error) {
			if n == 1 {
				if err := held.hold(r); err != nil {
					return nil, err
				}
			}
			return nil, errLostResponse
		}})
	f.assertKept(t, u, r)
	return held
}

// resumeAsTheWriteLands resumes upload u, and lands held, the interrupted
// run's final manifest write, just before the resume's own is sent, so the
// resume's CreateOnly write finds it at the key (#3154). It returns the
// resume's result and its pipeline, whose records say what it sent. The
// pipeline is closed once it has run, so a later run of the upload takes
// the lock of its runs (#3137).
func (f *lostManifestFixture) resumeAsTheWriteLands(t *testing.T, u lostManifestUpload, held *heldPut) (*Result,
	*Pipeline) {
	t.Helper()
	u.resume = true
	reached, proceed := make(chan struct{}), make(chan struct{})
	client := s3.NewFromConfig(f.cfg, func(o *s3.Options) {
		o.UsePathStyle = substrateURL != ""
		o.HTTPClient = &http.Client{Transport: &manifestKeyHook{next: http.DefaultTransport, key: f.manifestKey(u),
			put: func(n int, _ *http.Request) (*http.Response, error) {
				if n == 1 {
					close(reached)
					<-proceed
				}
				return nil, nil // sent on to S3
			}}}
		o.RetryMaxAttempts = 3
	})
	p, err := NewPipeline(f.config(u, client))
	require.NoError(t, err, "nothing is at the key yet, so the resume starts")
	type ran struct {
		r   *Result
		err error
	}
	done := make(chan ran, 1)
	go func() {
		r, err := runClosed(f.ctx, p, u.src)
		done <- ran{r, err}
	}()
	select {
	case <-reached:
	case <-time.After(60 * time.Second):
		close(proceed)
		t.Fatal("the resume never wrote its final manifest")
	}
	landed := held.land(t)
	close(proceed)
	res := <-done
	require.Equal(t, http.StatusOK, landed, "nothing was at the key, so the interrupted run's write is stored")
	require.NoError(t, res.err)
	require.NotNil(t, res.r)
	assert.False(t, res.r.Success, "this resume's manifest isn't the one stored")
	return res.r, p
}

// assertStoredWhileResuming checks what text, the errors of resume p of
// upload u, says of the final manifest stored at u's key as it ran, and
// returns the keys p sent a PUT for, which may be none (#3154 review,
// round 2). A resume never
// judges a final manifest it didn't write: it says one was stored, by
// whom it may have been, that it is kept and nothing is deleted, what the
// run sent, by its own records, and verify --deep as the way to judge it.
// It says the upload is complete only as what a resume says once verify
// passes, and no other resume advice.
func (f *lostManifestFixture) assertStoredWhileResuming(t *testing.T, u lostManifestUpload, p *Pipeline,
	text string) []string {
	t.Helper()
	sent := p.sentObjectKeys()
	var size int64
	for _, key := range sent {
		require.True(t, f.exists(key), "this run deletes nothing: %s", key)
		head, err := f.plain.HeadObject(f.ctx, &s3.HeadObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(key)})
		require.NoError(t, err)
		size += aws.ToInt64(head.ContentLength)
	}
	upload := "s3://" + f.bucket + "/" + u.prefix + "/uploads/" + u.uploadID
	assert.Contains(t, text, "a final manifest was stored at upload "+u.uploadID+"'s key while this resume ran: an "+
		"earlier run's write that S3 stored late, another run of this upload, or another writer. It is kept, and this "+
		"run deletes nothing")
	if len(sent) == 0 {
		assert.Contains(t, text, "This run sent no PUT of a data object")
	} else {
		assert.Contains(t, text, fmt.Sprintf("This run sent PUTs for %d data object(s) under %s/, %d bytes. Those "+
			"the stored manifest doesn't name stay billed", len(sent), upload, size),
			"the run's records know every size, which is what S3 stores")
	}
	assert.NotContains(t, text, "of unknown size")
	// Rounds 4 to 6: the host has the upload's local state, which is kept.
	// A verify that still fails is followed by a new upload of the source,
	// and the state is removed only once that verifies.
	assert.Contains(t, text, "Check it with `cargoship verify --deep "+upload+"`. If that passes, `cargoship resume "+
		u.uploadID+"` records the upload as complete. If it fails, and names a read that was refused (AccessDenied, "+
		"a KMS denial, throttling) or a missing flag, fix that and run it again. If it still fails, or fails any "+
		"other way, the upload isn't proved: store the source as a new upload with `cargoship upload "+
		shellarg.Quote(u.src)+" "+shellarg.Quote("s3://"+f.bucket+"/"+u.prefix)+" --force-restart`. Once that "+
		"upload verifies, "+
		"`cargoship resume clean "+u.uploadID+"` removes this one's local state: ")
	assertAdvice3154(t, text, "")
	for _, judged := range []string{"the upload is complete", "Run the resume again", "taken by another upload",
		"the upload's own", "holds the bytes it records"} {
		assert.NotContains(t, text, judged, "a resume doesn't judge a manifest it didn't write")
	}
	return sent
}

// TestResume_StartedOverUnderALateManifestNamesWhatDiffers pins #3154's
// review, rounds 1 and 2 (a). A resume that finds no saved progress starts
// the upload over under its ID, and stores its objects at that run's keys.
// When the interrupted run's final manifest lands as the resume runs, it
// names those keys with the bytes the interrupted run stored there, and the
// files changed since, so the resume stored other bytes at them. It said
// the upload is complete as that manifest has it, and to run the resume
// again, which exits 0 saying it already completed, and the restore then
// failed its checks. It judges that manifest no more: it says what it sent,
// and verify --deep, before the resume records the upload as complete.
func TestResume_StartedOverUnderALateManifestNamesWhatDiffers(t *testing.T) {
	f := newLostManifestFixture(t, false)
	u := newLostManifestUpload(t, "started-over-3154", false)
	held := f.interruptAtTheFinalWrite(t, u)

	// No saved progress: the resume starts over. The files changed since,
	// at the same sizes, so it packs them into chunks at the same keys.
	_, err := f.plain.DeleteObject(f.ctx, &s3.DeleteObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(f.partialKey(u))})
	require.NoError(t, err)
	writePrefixedFiles(t, u.src, "f", 8, 64<<10)

	r, p := f.resumeAsTheWriteLands(t, u, held)
	text := errorsText(r)
	t.Logf("errors: %s", text)
	sent := f.assertStoredWhileResuming(t, u, p, text)
	stored, err := f.download(u)
	require.NoError(t, err, "the interrupted run's manifest is stored")
	overwrote := false
	for _, c := range stored.Chunks {
		overwrote = overwrote || slices.Contains(sent, manifest.ResolveObjectKey(stored.Prefix, stored.Bucket, c.S3Key))
	}
	assert.True(t, overwrote, "the resume stored other bytes at a key the stored manifest names, so it can't be "+
		"called complete")
}

// TestResume_ANewChunkUnderALateManifestIsReported pins #3154's review,
// rounds 1 and 2 (b). A resume stores a new file's chunk at a key of its
// own, above every stored ID. When the interrupted run's final manifest
// lands as the resume runs, it doesn't name that chunk, and with the
// upload's ID taken nothing cleans it up, so it stayed billed, said
// nowhere. The error counts it among what the run sent, with its bytes, as
// billed where the stored manifest doesn't name it (#3187 removes it).
func TestResume_ANewChunkUnderALateManifestIsReported(t *testing.T) {
	f := newLostManifestFixture(t, false)
	u := newLostManifestUpload(t, "new-chunk-3154", false)
	held := f.interruptAtTheFinalWrite(t, u)
	writePrefixedFiles(t, u.src, "g", 1, 64<<10) // a new file, for a new chunk

	r, p := f.resumeAsTheWriteLands(t, u, held)
	text := errorsText(r)
	t.Logf("errors: %s", text)
	sent := f.assertStoredWhileResuming(t, u, p, text)
	stored, err := f.download(u)
	require.NoError(t, err)
	named := map[string]bool{}
	for _, c := range stored.Chunks {
		named[manifest.ResolveObjectKey(stored.Prefix, stored.Bucket, c.S3Key)] = true
	}
	unnamed := 0
	for _, key := range sent {
		if !named[key] {
			unnamed++
		}
	}
	assert.Positive(t, unnamed, "the new chunk is among what the run sent, and the stored manifest doesn't name it")

	require.NoError(t, os.Remove(filepath.Join(u.src, "g00000.dat")))
	f.assertRestores(t, u)
}
