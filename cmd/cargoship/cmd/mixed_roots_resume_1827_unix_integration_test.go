//go:build integration && unix

package cmd

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestUpload_StateRecordsAllowMixedRoots pins the record #1827's resume check
// reads: the resume state of an interrupted `upload --incremental` records
// whether it was run with --allow-mixed-roots, so a resume builds on a chain
// of two source roots only when the upload could. An upload that builds on no
// version records nothing. #3170: resume.LoadState requires it of every
// state that builds on a version and isn't a cycle's.
func TestUpload_StateRecordsAllowMixedRoots(t *testing.T) {
	e := newUploadEmulator(t)
	yes, no := true, false
	for i, c := range []struct {
		name string
		run  func(t *testing.T, v twoVersions, prev string) string
		want *bool
	}{
		{"a full upload", func(t *testing.T, v twoVersions, _ string) string {
			return e.interruptedUploadCmd(t, v.src, v.prefix+"-full", "--direct-upload=false")
		}, nil},
		{"--incremental", func(t *testing.T, v twoVersions, prev string) string {
			return e.interruptedUploadCmd(t, v.src, v.prefix, "--incremental", "--prev-manifest", prev, "--direct-upload=false")
		}, &no},
		{"--incremental --allow-mixed-roots, of another directory", func(t *testing.T, v twoVersions, prev string) string {
			return e.interruptedUploadCmd(t, copySource(t, v.src), v.prefix, "--incremental", "--prev-manifest", prev,
				"--direct-upload=false", "--allow-mixed-roots")
		}, &yes},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := newTwoVersions(t, e, fmt.Sprintf("mixed-state-1827-%d", i))
			rewriteVersion(t, v.src, "v3")
			id := c.run(t, v, e.prevManifestFile(t, v.prefix, v.parent))
			st, err := resume.LoadState(id)
			require.NoError(t, err)
			require.NotNil(t, st.Settings)
			assert.Equal(t, c.want, st.Settings.AllowMixedRoots)
		})
	}
}
