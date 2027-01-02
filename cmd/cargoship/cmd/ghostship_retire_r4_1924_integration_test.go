//go:build integration

package cmd

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// saveDuringList is a transport in front of the emulator that runs save
// once, at the first listing: the one the agent makes of a failed cycle's
// upload, between its check of the state's last save and its removal.
type saveDuringList struct {
	next http.RoundTripper
	once sync.Once
	save func()
}

func (s *saveDuringList) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" {
		s.once.Do(s.save)
	}
	return s.next.RoundTrip(r)
}

// TestRetireCycleStates_KeepsAStateSavedWhileItIsRetired pins #1924 review
// round 4's L1. The agent checked a failed cycle's last save, then listed
// its upload and recorded it, and only then removed the state. A resume that
// saved the state in that gap, as one does as it starts, had its fresh state
// and snapshot removed under it. The state's last save is read again just
// before the removal, and a state saved since within retireQuietPeriod is
// kept, with its upload not recorded as unfinished.
func TestRetireCycleStates_KeepsAStateSavedWhileItIsRetired(t *testing.T) {
	e := newUploadEmulator(t)
	p := retireParams1924(t, e, "gs-l1-1924")
	id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
	state := &resume.UploadState{UploadID: id, StartTime: time.Now(), SourceDir: p.sourcePath, Bucket: p.bucket,
		Prefix: p.prefix, Settings: &resume.UploadSettings{Cycle: resume.CycleGhostship, WriterID: p.writerID,
			TrackDeletes: new(false)}}
	require.NoError(t, resume.SaveState(state))
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })
	ageStates1924(t, id) // saved more than retireQuietPeriod ago
	storeChunk1924(t, e, p, id)

	hook := &saveDuringList{next: http.DefaultTransport, save: func() {
		if err := resume.SaveState(state); err != nil { // as a resume does as it starts
			t.Error(err)
		}
	}}
	p.s3Client = s3.NewFromConfig(aws.Config{Region: testRegion, BaseEndpoint: aws.String(substrateURL),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")},
		func(o *s3.Options) { o.UsePathStyle = true; o.HTTPClient = &http.Client{Transport: hook} })

	states, _, err := listFailedCycleStates()
	require.NoError(t, err)
	require.Len(t, states.of(p), 1)
	path := filepath.Join(t.TempDir(), "unfinished-uploads.json")
	u, _, err := loadUnfinishedUploadsAt(path)
	require.NoError(t, err)

	retired, errs := retireCycleStates(context.Background(), cycleRun{p: p, completed: true}, states, u, time.Now(),
		func(id string) error { return resume.DeleteStateNoting(id, resume.NotesTo(io.Discard)) })
	require.Empty(t, errs)
	assert.Empty(t, retired, "the state saved since isn't retired")
	assert.True(t, resume.StateExists(id), "it is kept under the resume")
	assert.Len(t, states.of(p), 1, "and still held")
	assert.Empty(t, u.Uploads, "its upload isn't recorded as unfinished")
	saved, _, err := loadUnfinishedUploadsAt(path)
	require.NoError(t, err)
	assert.Empty(t, saved.Uploads, "in the list on disk either")
}
