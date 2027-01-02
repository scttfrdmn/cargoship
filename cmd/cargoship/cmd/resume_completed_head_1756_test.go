package cmd

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// headAnswers is a manifest.S3ObjectReader whose HeadObjects answer in turn
// with errs (nil: the object is there), and NotFound after them.
type headAnswers struct {
	errs  []error
	heads int
}

func (h *headAnswers) GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	return nil, errors.New("headAnswers: no GetObject")
}

func (h *headAnswers) HeadObject(context.Context, *s3.HeadObjectInput, ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	i := h.heads
	h.heads++
	switch {
	case i >= len(h.errs):
		return nil, &smithy.GenericAPIError{Code: "NotFound"}
	case h.errs[i] != nil:
		return nil, h.errs[i]
	}
	return &s3.HeadObjectOutput{}, nil
}

// TestRefuseCompletedResume_MarksOnlyAStoredManifest pins #1786 review round
// 2, its first nit: a resume marks its upload's local state completed only
// when a final manifest's HEAD succeeds. A HEAD S3 denies (403 without
// s3:ListBucket, which a missing key answers too) or fails can't tell a
// completed upload from an interrupted one, so it returns its error and
// leaves the state as it is, to be resumed once the HEAD can run.
func TestRefuseCompletedResume_MarksOnlyAStoredManifest(t *testing.T) {
	notFound := &smithy.GenericAPIError{Code: "NotFound"}
	denied := &smithy.GenericAPIError{Code: "Forbidden", Message: "Forbidden"}
	failed := &smithy.GenericAPIError{Code: "InternalError", Message: "We encountered an internal error."}
	for _, c := range []struct {
		name      string
		errs      []error
		completed bool
	}{
		{"denied", []error{denied}, false},
		{"not found, then denied", []error{notFound, denied}, false},
		{"failed", []error{failed}, false},
		{"not found anywhere", nil, false},
		{"stored", []error{nil}, true},
		{"not found, then stored", []error{notFound, nil}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			state := &resume.UploadState{UploadID: "20261206-head1756", Bucket: "b", Prefix: "p",
				SourceDir: t.TempDir(), Settings: &resume.UploadSettings{}}
			require.NoError(t, resume.SaveState(state))
			t.Cleanup(func() { _ = resume.RemoveStateAsAsked(state.UploadID, io.Discard) })

			err := refuseCompletedResume(context.Background(), &headAnswers{errs: c.errs}, state)
			kept, lerr := resume.LoadState(state.UploadID)
			require.NoError(t, lerr, "the state is kept")
			assert.Equal(t, c.completed, kept.IsComplete(), "the state is marked completed only for a stored manifest")
			switch {
			case c.completed:
				assert.ErrorContains(t, err, "already completed")
			case c.errs == nil:
				assert.NoError(t, err, "an interrupted upload is resumed")
			default:
				assert.ErrorContains(t, err, "check whether upload "+state.UploadID+" already completed")
				assert.NotContains(t, err.Error(), "marked completed")
			}
		})
	}
}
