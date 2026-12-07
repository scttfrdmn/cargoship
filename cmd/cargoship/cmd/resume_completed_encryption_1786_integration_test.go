//go:build integration

package cmd

import (
	"fmt"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestUploadResume_ACompletedUploadKeepsItsEncryption pins #1786 review round
// 4, I1. Round 3 settled a resume that found its upload completed, with the
// source unchanged since, before the checks that hold a resume to the
// encryption its upload was started with: so `upload --resume --kms-key-id K`
// of a completed plaintext upload, or one under security.require_encryption,
// exited 0, "nothing to upload", and nothing said the data isn't under a key.
// Before round 3 the resume was refused for it, exit 2, and it is again, by
// the same checks (requireStartedEncryption, resumeEncryption), whether the
// state was found completed now or marked so by an earlier run. A flag that
// only shapes what a run writes, as --shard-count does, writes nothing here,
// so the run still exits 0.
func TestUploadResume_ACompletedUploadKeepsItsEncryption(t *testing.T) {
	const key = "alias/cargoship-test-1786-r4"
	for i, c := range []struct {
		name   string
		config string // the user config file, "" for none
		marked bool   // an earlier run found the upload completed, and marked its state
		args   func(st *resume.UploadState) []string
		usage  string // in the exit-2 refusal; "" when the run exits 0
	}{
		{"--kms-key-id, state found completed", "", false,
			func(*resume.UploadState) []string { return []string{"--kms-key-id", key} }, "was started without a KMS key"},
		{"--kms-key-id, state marked completed", "", true,
			func(*resume.UploadState) []string { return []string{"--kms-key-id", key} }, "was started without a KMS key"},
		{"security.require_encryption, state found completed", "security:\n  require_encryption: true\n", false,
			func(*resume.UploadState) []string { return nil }, "sets security.require_encryption"},
		{"security.require_encryption, state marked completed", "security:\n  require_encryption: true\n", true,
			func(*resume.UploadState) []string { return nil }, "sets security.require_encryption"},
		{"--shard-count, which writes nothing here", "", false,
			func(st *resume.UploadState) []string {
				return []string{"--shard-count", strconv.Itoa(st.ShardCount + 1)}
			}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("completed-encryption-1786-r4-%d", i)
			src, id := completedWithLeftState(t, e, prefix)
			if c.marked {
				out, err := e.upload(t, src, prefix, "--resume", "--direct-upload=false")
				require.NoError(t, err, out)
				require.Contains(t, out, "already completed — nothing to resume")
			}
			if c.config != "" {
				// After the upload, which require_encryption would have refused
				// without a key. The state dir moves with HOME, so the state is
				// copied there.
				st, err := resume.LoadState(id)
				require.NoError(t, err)
				encryptionConfigHome(t, c.config)
				require.NoError(t, resume.SaveState(st))
			}
			st, err := resume.LoadState(id)
			require.NoError(t, err)
			require.Equal(t, c.marked, st.IsComplete())
			if c.usage == "" {
				require.Positive(t, st.ShardCount, "a resume of it refuses another --shard-count")
			}
			before := e.keys(t, prefix)

			out, err := e.upload(t, src, prefix, append([]string{"--resume", "--direct-upload=false"}, c.args(st)...)...)
			assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded")
			kept, lerr := resume.LoadState(id)
			require.NoError(t, lerr, "the state is kept")
			assert.True(t, kept.IsComplete(), "marked completed")
			if c.usage == "" {
				require.NoError(t, err, out)
				assert.Contains(t, out, "Upload "+id+" already completed — nothing to resume")
				return
			}
			require.Error(t, err, "a completed upload isn't done under encryption it wasn't stored with:\n%s", out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, c.usage)
			assert.NotContains(t, out, "nothing to resume", "it doesn't say there is nothing to upload")
		})
	}
}

// TestUploadResume_AChangedCompletedUploadTakesTheRunsFlags pins the order
// round 3 set, which the merge with #1684's settleResume keeps (#1786 review
// round 4): a resume that finds its upload completed, with the source changed
// since, is a new upload, so it takes the run's own flags. Settled after the
// checks that hold a resume to its upload's settings (settleResume), a
// --shard-count other than the upload's exited 2.
func TestUploadResume_AChangedCompletedUploadTakesTheRunsFlags(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "completed-changed-flags-1786-r4"
	src, id := completedWithLeftState(t, e, prefix)
	st, err := resume.LoadState(id)
	require.NoError(t, err)
	require.Positive(t, st.ShardCount, "a resume of it refuses another --shard-count")
	newTonight(t, src)

	out, err := e.upload(t, src, prefix, "--resume", "--direct-upload=false", "--shard-count", strconv.Itoa(st.ShardCount+1))
	require.NoError(t, err, out)
	assert.Contains(t, out, "changed since")
	other, holds := e.otherUpload(t, prefix, id, "new-tonight.dat")
	assert.True(t, holds, "new upload %s stores new-tonight.dat", other)
}
