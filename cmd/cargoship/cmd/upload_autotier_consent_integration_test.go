//go:build integration

package cmd

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// uploadWithStdin runs upload with stdin bound to in, which the confirmation
// prompt reads. e.upload leaves stdin to cobra's default.
func (e *uploadEmulator) uploadWithStdin(t *testing.T, in *os.File, src, prefix string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	c := NewUploadCmd()
	c.SetArgs(append([]string{src, "s3://" + e.bucket + "/" + prefix,
		"--region", testRegion, "--ignore-budget"}, args...))
	c.SetIn(in)
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	err := c.Execute()
	return out.String(), err
}

// devNull opens the null device, a stdin that is not a terminal.
func devNull(t *testing.T) *os.File {
	t.Helper()
	f, err := os.Open(os.DevNull)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })
	return f
}

// TestUpload_AutoTierQuietIsNotConsent pins #1242. The GLACIER/DEEP_ARCHIVE
// confirmation was skipped under --quiet, so a script that added --quiet to cut
// log noise accepted the archive classes' minimum durations and multi-hour
// restores without being asked. Without a terminal and without --yes, the
// upload is now refused with a usage error, and nothing is written.
func TestUpload_AutoTierQuietIsNotConsent(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"old.dat": "cargoship-test auto-tier\n"})

	for i, args := range [][]string{
		{"--auto-tier", "--quiet"},
		{"--auto-tier"},
		{"--auto-tier", "--quiet", "--tier-max", "GLACIER"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			prefix := "tier-refused-" + string(rune('a'+i))
			out, err := e.uploadWithStdin(t, devNull(t), src, prefix, args...)
			require.Error(t, err, "%v without --yes and without a terminal must be refused", args)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v: %v", args, err)
			assert.Contains(t, err.Error(), "--yes")
			assert.Contains(t, err.Error(), "--tier-max STANDARD_IA")
			assert.NotContains(t, out, "Proceeding with --auto-tier")
			assert.Empty(t, e.keys(t, prefix), "a refused upload writes nothing")
		})
	}
}

// TestUpload_AutoTierConsentStillWorks: --yes, and a --tier-max that keeps data
// out of the archive classes, still upload without a prompt.
func TestUpload_AutoTierConsentStillWorks(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"old.dat": "cargoship-test auto-tier\n"})
	for i, args := range [][]string{
		{"--auto-tier", "--quiet", "--yes"},
		{"--auto-tier", "--quiet", "--tier-max", "STANDARD_IA"},
		{"--auto-tier", "--quiet", "--tier-max", "STANDARD"},
	} {
		_, err := e.uploadWithStdin(t, devNull(t), src, "tier-ok-"+string(rune('a'+i)), args...)
		require.NoError(t, err, "%v", args)
	}
}
