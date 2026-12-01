package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResumeTransferMode: `upload --resume` keeps the recorded transfer mode,
// and a direct-mode flag that asks for the other one is a usage error (#1282).
func TestResumeTransferMode(t *testing.T) {
	state := func(mode string) *resume.UploadState {
		return &resume.UploadState{UploadID: "20261201-abcd1234", Settings: &resume.UploadSettings{TransferMode: mode}}
	}
	for _, tc := range []struct {
		name                          string
		st                            *resume.UploadState
		directUpload, force, noDirect bool
		want                          string
		usage                         bool
	}{
		{name: "chunked, no flags", st: state(resume.TransferModeChunked), want: resume.TransferModeChunked},
		{name: "chunked, --direct-upload=false", st: state(resume.TransferModeChunked), noDirect: true, want: resume.TransferModeChunked},
		{name: "chunked, --direct-upload", st: state(resume.TransferModeChunked), directUpload: true, usage: true},
		{name: "chunked, --force-direct-upload", st: state(resume.TransferModeChunked), force: true, usage: true},
		{name: "direct, no flags", st: state(resume.TransferModeDirect), want: resume.TransferModeDirect},
		{name: "direct, --direct-upload", st: state(resume.TransferModeDirect), directUpload: true, want: resume.TransferModeDirect},
		{name: "direct, --direct-upload=false", st: state(resume.TransferModeDirect), noDirect: true, usage: true},
		{name: "not recorded", st: state(""), directUpload: true, want: ""},
		{name: "no settings", st: &resume.UploadState{UploadID: "x"}, want: ""},
		{name: "no state", st: nil, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resumeTransferMode(tc.st, tc.directUpload, tc.force, tc.noDirect)
			if tc.usage {
				require.Error(t, err)
				assert.Equal(t, ExitUsage, ExitCode(err))
				assert.Contains(t, err.Error(), "--force-restart")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
