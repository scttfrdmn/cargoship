//go:build integration

package pipeline

import (
	"net/http"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResume_AManifestThatLandsAsItRunsIsTheUploadsOwn pins #3154. An
// upload whose final manifest's write went unanswered ends interrupted
// (#3136), and its resume is the way on. When S3 stores that write after the
// resume starts and before the resume's own, the resume's CreateOnly write
// finds a manifest at the key. It said "upload ID … was taken by another
// upload while this one ran", though no other upload has this one's ID: the
// manifest is the interrupted run's own. It says so now, that the upload is
// complete, and that a resume run again says it already completed, which
// it does. Nothing is deleted either way.
func TestResume_AManifestThatLandsAsItRunsIsTheUploadsOwn(t *testing.T) {
	f := newLostManifestFixture(t, false)
	u := newLostManifestUpload(t, "late-3154", false)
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

	// The resume's write waits for the interrupted run's to land first.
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

	text := errorsText(res.r)
	t.Logf("errors: %s", text)
	assert.False(t, res.r.Success, "this resume's manifest isn't the one stored")
	assert.NotContains(t, text, "taken by another upload", "no other upload has this one's ID")
	assert.Contains(t, text, "upload "+u.uploadID+"'s final manifest was stored while this resume ran")
	assert.Contains(t, text, "the upload is complete")
	assert.Contains(t, text, "Run the resume again")
	f.assertRestores(t, u)

	// The way on the error says.
	_, err = f.run(t, u, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already completed")
}
