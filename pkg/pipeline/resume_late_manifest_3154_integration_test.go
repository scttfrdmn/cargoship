//go:build integration

package pipeline

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResume_AManifestThatLandsAsItRunsIsTheUploadsOwn pins #3154. An
// upload whose final manifest's write went unanswered ends interrupted
// (#3136), and its resume is the way on. When S3 stores that write after the
// resume starts and before the resume's own, the resume's CreateOnly write
// finds a manifest at the key. It said "upload ID … was taken by another
// upload while this one ran", though no other upload has this one's ID.
// Review round 2: it doesn't judge the manifest either (it said it was the
// upload's own, and complete). It says one was stored, and kept, what the
// run sent, and to verify it before a resume records the upload as
// complete. Here it is the interrupted run's, which restores, and the
// resume then says the upload already completed. Nothing is deleted.
func TestResume_AManifestThatLandsAsItRunsIsTheUploadsOwn(t *testing.T) {
	f := newLostManifestFixture(t, false)
	u := newLostManifestUpload(t, "late-3154", false)
	held := f.interruptAtTheFinalWrite(t, u)

	r, p := f.resumeAsTheWriteLands(t, u, held)
	text := errorsText(r)
	t.Logf("errors: %s", text)
	f.assertStoredWhileResuming(t, u, p, text)
	f.assertRestores(t, u) // what verify --deep checks

	// The way on the error gives, once that passes.
	u.resume = true
	_, err := f.run(t, u, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already completed")
}
