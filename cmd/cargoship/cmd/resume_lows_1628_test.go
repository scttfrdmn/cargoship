package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResumeStorageClass pins #1628's rule for the storage class of an
// `upload --resume`: the one the upload started with, unless --storage-class
// names another, or --auto-tier is turned on or off, which exit 2.
func TestResumeStorageClass(t *testing.T) {
	plain := &resume.UploadState{UploadID: "u", StorageClass: "STANDARD_IA", Settings: &resume.UploadSettings{}}
	tiered := &resume.UploadState{UploadID: "u", StorageClass: "STANDARD", Settings: &resume.UploadSettings{Tier: &resume.TierSettings{}}}
	old := &resume.UploadState{UploadID: "u", StorageClass: "GLACIER"} // saved before #1011's settings
	tests := []struct {
		name      string
		state     *resume.UploadState
		class     string
		classSet  bool
		autoTier  bool
		want      string
		wantUsage string
	}{
		{"the flag's default", plain, "STANDARD", false, false, "STANDARD_IA", ""},
		{"the config file's default", plain, "GLACIER", false, false, "STANDARD_IA", ""},
		{"the same class", plain, "standard_ia", true, false, "STANDARD_IA", ""},
		{"another class", plain, "GLACIER", true, false, "", "--storage-class STANDARD_IA"},
		{"--auto-tier added", plain, "STANDARD", false, true, "", "without --auto-tier"},
		{"--auto-tier kept", tiered, "STANDARD", false, true, "STANDARD", ""},
		{"--auto-tier dropped", tiered, "STANDARD", false, false, "", "with --auto-tier"},
		{"a state with no settings", old, "STANDARD", false, false, "GLACIER", ""},
		{"a state with no class", &resume.UploadState{UploadID: "u"}, "GLACIER", true, false, "GLACIER", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resumeStorageClass(tt.state, tt.class, tt.classSet, tt.autoTier)
			if tt.wantUsage == "" {
				require.NoError(t, err)
				assert.Equal(t, tt.want, got)
				return
			}
			require.Error(t, err)
			assert.Equal(t, ExitUsage, ExitCode(err))
			assert.ErrorContains(t, err, tt.wantUsage)
			assert.ErrorContains(t, err, "--force-restart")
		})
	}
}

// TestResumeFailure pins #1628: a failed resume says why, and how many
// errors there were.
func TestResumeFailure(t *testing.T) {
	var warn bytes.Buffer
	errs := make([]error, 7)
	for i := range errs {
		errs[i] = fmt.Errorf("chunk %d: refused", i)
	}
	err := resumeFailure(&warn, "u", &pipeline.Result{Errors: errs})
	assert.ErrorIs(t, err, errs[0])
	assert.ErrorContains(t, err, "7 error(s)")
	assert.ErrorContains(t, err, "`cargoship resume u`")
	assert.Contains(t, warn.String(), "chunk 4: refused")
	assert.NotContains(t, warn.String(), "chunk 5: refused")
	assert.Contains(t, warn.String(), "and 2 more errors")

	err = resumeFailure(&warn, "u", &pipeline.Result{})
	assert.ErrorContains(t, err, "reported no error")
}

// TestResumeInterruptedError: a stopped resume exits as a stopped upload does,
// and names the command that continues it.
func TestResumeInterruptedError(t *testing.T) {
	err := error(&resumeInterruptedError{&InterruptedError{Signal: syscall.SIGINT, UploadID: "u"}})
	var interrupted *InterruptedError
	require.True(t, errors.As(err, &interrupted))
	assert.Equal(t, ExitInterrupted, ExitCode(err))
	assert.ErrorContains(t, err, "`cargoship resume u`")
	assert.NotContains(t, err.Error(), "--resume")
}
