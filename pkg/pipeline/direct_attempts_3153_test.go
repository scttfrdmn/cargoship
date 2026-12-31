package pipeline

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
)

// changingHTTP is scriptedHTTP that calls change once each PUT it answers
// was read, as a file that changes while it is sent.
type changingHTTP struct {
	*scriptedHTTP
	change func()
}

func (c *changingHTTP) Do(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPut {
		defer c.change()
	}
	return c.scriptedHTTP.Do(r)
}

// TestDirectUpload_LeftOutFileKeepsWhatAnyAttemptMayStore pins #3153. A
// direct file that changed during each of its PUTs is left out (#1766), and
// the object a PUT of it may have stored, which no manifest names, is deleted
// once the run's manifest is stored, or counted (#2311). Whether a PUT may
// have stored one was taken from its last attempt's error alone. When an
// attempt's answer was lost, or was a 5xx, and S3 refused the SDK's retry,
// the PUT was taken to have stored nothing, though S3 can store that
// attempt, after the run too, and nothing then deleted or counted its
// object. A PUT stored nothing only when S3 refused each of its attempts,
// or never got one, as the final manifest's write is settled (#3136).
func TestDirectUpload_LeftOutFileKeepsWhatAnyAttemptMayStore(t *testing.T) {
	const body = "cargoship-test 3153 version 1\n"
	for _, tc := range []struct {
		name    string
		answers []int // scriptedHTTP's, each request in turn, the last repeated
		sent    int   // the requests the run sends
		left    bool  // an object may be left
	}{
		{"an answer lost, then S3 refuses the retry", []int{answerLost, http.StatusForbidden}, 4, true},
		{"a 500, then S3 refuses the retry", []int{http.StatusInternalServerError, http.StatusForbidden}, 4, true},
		{"S3 refuses each attempt", []int{http.StatusForbidden}, 3, false},
		{"no attempt connected", []int{answerDialRefused}, 9, false},
		{"S3 stores the last PUT", []int{http.StatusForbidden, http.StatusForbidden, http.StatusOK}, 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := t.TempDir()
			p := filepath.Join(src, "torn.img")
			require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
			scanned := time.Now().Add(-time.Hour).Truncate(time.Second)
			require.NoError(t, os.Chtimes(p, scanned, scanned))
			n := 0
			script := &scriptedHTTP{answers: tc.answers}
			client := scriptedClient(&changingHTTP{scriptedHTTP: script, change: func() {
				n++
				at := scanned.Add(time.Duration(n) * time.Minute)
				// On the SDK's goroutine: assert, not require (#1834).
				assert.NoError(t, os.Chtimes(p, at, at))
			}})

			job := runDirectJob(t, client, &sentBytesBuilder{}, src, chunking.File{Path: p, Size: int64(len(body)), ModTime: scanned})

			require.NoError(t, job.Error, "a file left out doesn't fail the job")
			skipped := job.SkippedFiles()
			require.Len(t, skipped, 1)
			assert.Equal(t, SkipChanged, skipped[0].Reason)
			assert.Equal(t, tc.sent, script.sent, "the requests sent")
			if !tc.left {
				assert.Nil(t, skipped[0].object, "no attempt can have stored an object, so none is left to delete")
				return
			}
			require.NotNil(t, skipped[0].object, "the object an attempt S3 didn't refuse may store, which the run deletes or counts")
			assert.Equal(t, "uploads/u/files/torn.img", skipped[0].object.key)
			assert.Equal(t, int64(len(body)), skipped[0].object.size)
		})
	}
}

// TestWriteAnswers_MayHaveStored pins how #3153 judges one write of an
// object: by its own attempts, the ones recorded since it started, on a
// client that records them; by its error alone on one that doesn't.
func TestWriteAnswers_MayHaveStored(t *testing.T) {
	refused := responseError(http.StatusForbidden, "AccessDenied")
	lost := responseError(0, "")
	recorded := func(unsure int) *writeAnswers { return &writeAnswers{called: true, started: true, unsureN: unsure} }
	for _, tc := range []struct {
		name  string
		a     *writeAnswers
		since int
		err   error
		want  bool
	}{
		{"stored", recorded(1), 0, nil, true},
		{"refused, after an attempt of its own S3 didn't refuse", recorded(1), 0, refused, true},
		{"refused at each of its attempts", recorded(0), 0, refused, false},
		{"refused at each of its attempts, after an earlier write's", recorded(2), 2, refused, false},
		{"lost, and recorded as not refused", recorded(1), 0, lost, true},
		{"nothing recorded: refused", nil, 0, refused, false},
		{"nothing recorded: lost", nil, 0, lost, true},
		{"nothing recorded: stored", nil, 0, nil, true},
		{"a client that doesn't record: refused", &writeAnswers{called: true}, 0, refused, false},
		{"a client that doesn't record: lost", &writeAnswers{called: true}, 0, lost, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.a.mayHaveStored(tc.since, tc.err))
		})
	}
	assert.Zero(t, (*writeAnswers)(nil).unsureAttempts())
	a := &writeAnswers{}
	a.note("PutObject", true, lost)
	a.note("PutObject", true, refused)
	assert.Equal(t, 1, a.unsureAttempts(), "an attempt sent and not refused counts; a refused one doesn't")
}
