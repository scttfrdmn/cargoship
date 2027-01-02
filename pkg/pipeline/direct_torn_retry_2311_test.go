package pipeline

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
)

// putOutcome is how tornRetryS3Client answers one PUT.
type putOutcome int

const (
	putStores  putOutcome = iota // S3 stores the bytes sent
	putRefused                   // S3 refuses them (BadDigest): it stores nothing
	putFails                     // a 500: S3 may or may not have stored them
)

// tornRetryS3Client answers the nth PutObject as outcomes[n-1] says. After
// each, while the PUT is still being answered, it calls change for the PUTs
// listed in changeOn: a file that changed as it was sent.
type tornRetryS3Client struct {
	mockS3Client
	outcomes []putOutcome
	changeOn map[int]bool
	change   func()

	mu     sync.Mutex
	calls  int
	stored []byte // the object S3 holds: the bytes of the last PUT it stored
	held   bool
}

func (c *tornRetryS3Client) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	c.mu.Lock()
	c.calls++
	n := c.calls
	c.mu.Unlock()
	body, err := io.ReadAll(in.Body)
	if err != nil {
		return nil, err
	}
	if c.changeOn[n] {
		c.change()
	}
	switch c.outcomes[n-1] {
	case putRefused:
		return nil, responseError(http.StatusBadRequest, "BadDigest")
	case putFails:
		return nil, responseError(http.StatusInternalServerError, "InternalError")
	}
	c.mu.Lock()
	c.stored, c.held = body, true
	c.mu.Unlock()
	return &s3.PutObjectOutput{ETag: aws.String(`"e"`)}, nil // #3170: as S3 gives one for every PUT
}

// TestDirectUpload_LeftOutFileKeepsTheObjectAnEarlierPUTStored pins #2311. A
// direct file that changed during each of its PUTs is left out (#1766), and
// the object a PUT of it stored, which no manifest names, is deleted once the
// run's manifest is stored, or counted in Undeleted (deleteSkippedObjects).
// Whether one was stored was taken from the last PUT alone. When an earlier
// PUT stored the file and S3 refused the later ones (BadDigest, as the file
// changed while they were sent), the earlier PUT's object stays in S3, and the
// run neither deleted nor counted it: a storage leak nothing reported. The
// object is the one the last PUT that may have stored one left: one S3 didn't
// refuse.
func TestDirectUpload_LeftOutFileKeepsTheObjectAnEarlierPUTStored(t *testing.T) {
	const first = "cargoship-test 2311 version 1\n"
	for _, tc := range []struct {
		name     string
		outcomes []putOutcome
		changeOn map[int]bool
		grow     bool  // each change appends to the file
		wantSize int64 // the bytes of the object left; -1: none was left
	}{
		{"the first PUT is stored and S3 refuses the rest",
			[]putOutcome{putStores, putRefused, putRefused}, map[int]bool{1: true, 2: true, 3: true}, false, int64(len(first))},
		{"the size is the last stored PUT's",
			[]putOutcome{putStores, putStores, putRefused}, map[int]bool{1: true, 2: true, 3: true}, true, int64(len(first) + 7)},
		{"a 500 may have stored the file",
			[]putOutcome{putFails, putRefused, putRefused}, map[int]bool{2: true, 3: true}, false, int64(len(first))},
		{"S3 refuses each PUT: nothing is stored",
			[]putOutcome{putRefused, putRefused, putRefused}, map[int]bool{1: true, 2: true, 3: true}, false, -1},
		{"S3 stores each PUT",
			[]putOutcome{putStores, putStores, putStores}, map[int]bool{1: true, 2: true, 3: true}, false, int64(len(first))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := t.TempDir()
			p := filepath.Join(src, "torn.img")
			require.NoError(t, os.WriteFile(p, []byte(first), 0o600))
			scanned := time.Now().Add(-time.Hour).Truncate(time.Second)
			require.NoError(t, os.Chtimes(p, scanned, scanned))
			n := 0
			client := &tornRetryS3Client{outcomes: tc.outcomes, changeOn: tc.changeOn, change: func() {
				n++
				if tc.grow {
					f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o600)
					// On the uploader's worker: assert, not require (#1834).
					if assert.NoError(t, err) {
						_, err = f.WriteString("change\n")
						assert.NoError(t, err)
						assert.NoError(t, f.Close())
					}
				}
				at := scanned.Add(time.Duration(n) * time.Minute)
				assert.NoError(t, os.Chtimes(p, at, at))
			}}
			job := runDirectJob(t, client, &sentBytesBuilder{}, src, chunking.File{Path: p, Size: int64(len(first)), ModTime: scanned})

			require.NoError(t, job.Error, "a file left out doesn't fail the job")
			skipped := job.SkippedFiles()
			require.Len(t, skipped, 1)
			assert.Equal(t, SkipChanged, skipped[0].Reason)
			assert.Equal(t, 3, client.calls)
			if tc.wantSize < 0 {
				assert.False(t, client.held, "the fake stored nothing")
				assert.Nil(t, skipped[0].object, "no object is left to delete")
				return
			}
			require.NotNil(t, skipped[0].object, "the object an earlier PUT left, which the run deletes or counts")
			assert.Equal(t, "uploads/u/files/torn.img", skipped[0].object.key)
			assert.Equal(t, tc.wantSize, skipped[0].object.size, "the bytes the object it left holds")
			if client.held {
				assert.Equal(t, int64(len(client.stored)), skipped[0].object.size)
			}
		})
	}
}
