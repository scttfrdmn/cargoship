//go:build integration && unix

package cmd

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResume_ADeniedLegacyVersionListingIsNamed pins #1778 nit 1. The version
// check lists the destination's uploads/ and the legacy //uploads/, where
// versions before v0.44.0 stored a trailing-slash prefix's manifests (#1012). A
// policy that grants s3:ListBucket only on P/uploads/* denies the legacy
// listing, and the refusal said the check needs s3:ListBucket on P/uploads/,
// which the role can already list. It names the legacy prefix too.
func TestResume_ADeniedLegacyVersionListingIsNamed(t *testing.T) {
	for i, c := range resumeCmds1759 {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			u, prev := interruptedIncrementalCmd(t, e, fmt.Sprintf("resume-1778-legacy-%d", i))
			lf := newListFaultOn(t, e, u, u.prefix+"//uploads/", http.StatusForbidden, "AccessDenied", false)
			endpointFor1625(t, lf.url)

			out, err := c.run(t, e, u, prev)
			require.Positive(t, lf.hit.Load(), "the legacy prefix was never listed: %v\n%s", err, out)
			require.Error(t, err, out)
			t.Log(err)
			assert.ErrorContains(t, err, "s3:ListBucket")
			assert.ErrorContains(t, err, "s3://"+e.bucket+"/"+u.prefix+"//uploads/", "the denied prefix is named")
			assert.True(t, resume.StateExists(u.id), "the local state is kept")
			assert.Zero(t, lf.dataWrites.Load(), "nothing is uploaded")
		})
	}
}
