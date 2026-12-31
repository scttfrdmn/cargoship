//go:build integration

package pipeline

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
// resume's CreateOnly write finds it at the key (#3154).
func (f *lostManifestFixture) resumeAsTheWriteLands(t *testing.T, u lostManifestUpload, held *heldPut) *Result {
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
		r, err := p.Run(f.ctx, u.src)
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
	return res.r
}

// TestResume_StartedOverUnderALateManifestNamesWhatDiffers pins #3154's
// review, round 1 (a). A resume that finds no saved progress starts the
// upload over under its ID, and stores its objects at that run's keys. When
// the interrupted run's final manifest lands as the resume runs, it names
// those keys with the bytes the interrupted run stored there, and the files
// changed since, so the resume stored other bytes at them. It said the
// upload is complete as that manifest has it, and to run the resume again,
// which exits 0 saying it already completed, and the restore then failed
// its checks. It names the objects now, says those files may not restore,
// and points at verify --deep, not at the resume.
func TestResume_StartedOverUnderALateManifestNamesWhatDiffers(t *testing.T) {
	f := newLostManifestFixture(t, false)
	u := newLostManifestUpload(t, "started-over-3154", false)
	held := f.interruptAtTheFinalWrite(t, u)

	// No saved progress: the resume starts over. The files changed since,
	// at the same sizes, so it packs them into chunks at the same keys.
	_, err := f.plain.DeleteObject(f.ctx, &s3.DeleteObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(f.partialKey(u))})
	require.NoError(t, err)
	writePrefixedFiles(t, u.src, "f", 8, 64<<10)

	r := f.resumeAsTheWriteLands(t, u, held)
	text := errorsText(r)
	t.Logf("errors: %s", text)
	stored, err := f.download(u)
	require.NoError(t, err, "the interrupted run's manifest is stored")
	var named []string
	for _, c := range stored.Chunks {
		named = append(named, "s3://"+f.bucket+"/"+manifest.ResolveObjectKey(stored.Prefix, stored.Bucket, c.S3Key))
	}
	assert.Contains(t, text, "upload "+u.uploadID+"'s final manifest was stored while this resume ran")
	assert.NotContains(t, text, "the upload is complete", "the objects it names hold other bytes now")
	assert.NotContains(t, text, "Run the resume again", "that exits 0, saying the upload already completed")
	assert.Regexp(t, `this run stored [1-9]\d* object\(s\) it names with other bytes than it records`, text)
	assert.Contains(t, text, "may not restore")
	assert.Contains(t, text, "cargoship verify --deep s3://"+f.bucket+"/"+u.prefix+"/uploads/"+u.uploadID)
	found := false
	for _, url := range named {
		found = found || strings.Contains(text, url)
	}
	assert.True(t, found, "the error names a key whose bytes differ: %v", named)
}

// TestResume_ANewChunkUnderALateManifestIsReported pins #3154's review,
// round 1 (b). A resume stores a new file's chunk at a key of its own, above
// every stored ID. When the interrupted run's final manifest lands as the
// resume runs, it doesn't name that chunk, and with the upload's ID taken
// nothing cleans it up, so it stayed billed, said nowhere. The error now
// counts it, with its bytes and key, as named by no manifest.
func TestResume_ANewChunkUnderALateManifestIsReported(t *testing.T) {
	f := newLostManifestFixture(t, false)
	u := newLostManifestUpload(t, "new-chunk-3154", false)
	held := f.interruptAtTheFinalWrite(t, u)
	writePrefixedFiles(t, u.src, "g", 1, 64<<10) // a new file, for a new chunk

	r := f.resumeAsTheWriteLands(t, u, held)
	text := errorsText(r)
	t.Logf("errors: %s", text)
	stored, err := f.download(u)
	require.NoError(t, err)
	named := map[string]bool{}
	for _, c := range stored.Chunks {
		named[manifest.ResolveObjectKey(stored.Prefix, stored.Bucket, c.S3Key)] = true
	}
	m := regexp.MustCompile(`Left under the upload, named by no manifest and billed: (\d+) object\(s\), (\d+) bytes: (s3://[^\s,]+?)(?:, |: | \()`).
		FindStringSubmatch(text)
	require.NotNil(t, m, "what the resume stored that the manifest doesn't name is reported")
	n, _ := strconv.Atoi(m[1])
	bytes, _ := strconv.ParseInt(m[2], 10, 64)
	assert.GreaterOrEqual(t, n, 1)
	assert.Positive(t, bytes)
	key := m[3][len("s3://"+f.bucket+"/"):]
	assert.False(t, named[key], "the key reported isn't one the manifest names: %s", key)
	assert.True(t, f.exists(key), "the key reported is stored: %s", key)
	assert.Contains(t, text, "the upload is complete as that manifest has it",
		"what this run stored that the manifest names, none, holds what it records")

	require.NoError(t, os.Remove(filepath.Join(u.src, "g00000.dat")))
	f.assertRestores(t, u)
}
