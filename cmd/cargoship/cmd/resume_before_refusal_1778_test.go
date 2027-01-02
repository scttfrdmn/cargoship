package cmd

import (
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestBeforeRefusal pins #1778 nit 2: of the refusals of the version check
// before a resume uploads anything, only a number another upload holds shows
// the resume can't complete, so only it says to delete what the upload stored
// and its local state. Every refusal but a denied listing was abandoned, so
// one the check gave later would have removed the state of a resume that
// could still complete. #1795 review round 2: none removes the state, since
// the resume has written nothing.
func TestBeforeRefusal(t *testing.T) {
	for i, tc := range []struct {
		name     string
		err      func(id string) error
		hopeless bool
	}{
		{"a number another upload holds", func(id string) error {
			return &versionTakenError{uploadID: id, datasetID: "d", ordinal: 3,
				taken: &manifest.Manifest{UploadID: "other", VersionOrdinal: 3}}
		}, true},
		{"a denied listing", func(id string) error {
			return &versionUnlistedError{uploadID: id, datasetID: "d", ordinal: 3, bucket: "b", prefix: "p",
				err: errors.New("cargoship-test 1778: AccessDenied")}
		}, false},
		{"any other refusal", func(string) error {
			return errors.New("cargoship-test 1778: a refusal the check may give later")
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := fmt.Sprintf("20261206-1778%012d", i)
			state := &resume.UploadState{UploadID: id, Bucket: "b", Prefix: "p", StartTime: time.Now()}
			require.NoError(t, resume.SaveState(state))
			t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })
			refusal := tc.err(id)

			err := beforeRefusal(refusal, state)
			require.ErrorIs(t, err, refusal)
			assert.True(t, resume.StateExists(id), "a refusal before anything is written keeps the local state")
			if tc.hopeless {
				assert.ErrorContains(t, err, "its local resume state is kept")
				assert.ErrorContains(t, err, "`cargoship delete s3://b/p/uploads/"+id+"`")
				assert.ErrorContains(t, err, "`cargoship resume clean "+id+"`")
				return
			}
			assert.Equal(t, refusal, err, "the refusal is returned as it is")
		})
	}
}
