package cmd

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResumeParentRefusal pins #1625's refusal: a resume whose parent is gone
// names the delete of what the interrupted upload stored, which nothing else
// removes; any other failure is returned as it is.
func TestResumeParentRefusal(t *testing.T) {
	state := &resume.UploadState{UploadID: "20261205-child", Bucket: "b", Prefix: "p"}

	gone := incrementalParentError(&parentChangedError{uploadID: "20261205-parent", what: "was deleted"})
	err := resumeParentRefusal(state, gone)
	var changed *parentChangedError
	assert.True(t, errors.As(err, &changed))
	assert.ErrorContains(t, err, "20261205-parent")
	assert.ErrorContains(t, err, "`cargoship delete s3://b/p/uploads/20261205-child`")

	other := errors.New("list s3://b/p/uploads/20261205-parent/: throttled")
	assert.Equal(t, other, resumeParentRefusal(state, other))
}
