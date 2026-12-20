//go:build integration && unix

package cmd

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestSync_InterruptedWithATrustedKey_Resumes pins #2620 on the emulator,
// the issue's repro. A dataset moves to a new KMS key: v1 is sealed under
// K1, and the next sync runs with --kms-key-id K2 --trust-manifest-key K1.
// A SIGINT stopped that sync, which said to run `cargoship resume <id>`; the
// resume refused, since the version it builds on is sealed under K1, and
// said `cargoship resume` takes no --trust-manifest-key. The sync's message
// now names `cargoship resume <id> --trust-manifest-key K1`, which completes
// the version, and a resume without the key names that command.
func TestSync_InterruptedWithATrustedKey_Resumes(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	k1, k2 := e.newKey(t), e.newKey(t)
	const prefix = "sync-resume-trust-2620"
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "first.txt"), []byte("cargoship-test 2620 first\n"), 0o600))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k1, "--encrypt-manifest"))
	v1 := encryptedVersions(t, e, prefix)
	require.Len(t, v1, 1)

	// Three chunks of changes, so the signal comes with two left to resume.
	for i := 0; i < interruptedFiles; i++ {
		buf := make([]byte, 4<<10)
		_, err := rand.Read(buf)
		require.NoError(t, err)
		copy(buf, fmt.Sprintf("cargoship-test 2620 %04d\n", i))
		require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("f%04d.dat", i)), buf, 0o600))
	}
	r := e.signalledSync(t, src, prefix, prefix, syscall.SIGINT,
		"--kms-key-id", k2, "--encrypt-manifest", "--trust-manifest-key", k1)
	require.Error(t, r.err, r.out)
	assert.Equal(t, ExitInterrupted, ExitCode(r.err), "%v", r.err)
	again := "cargoship resume " + r.id + " --trust-manifest-key " + k1
	assert.ErrorContains(t, r.err, "run `"+again+"` to continue it", "the sync names the resume that trusts K1")
	require.True(t, resume.StateExists(r.id))

	useEndpoint(t, substrateURL)
	out, err := runResumeCmd(t, r.id)
	require.Error(t, err, "without the key, the resume refuses the version sealed under K1: %s", out)
	assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
	assert.ErrorContains(t, err, "run `"+again+"`", "and names the resume that trusts it")
	assert.NotContains(t, err.Error(), "takes no --trust-manifest-key")
	assert.True(t, resume.StateExists(r.id), "the refusal keeps the state")

	out, err = runResumeCmd(t, r.id, "--trust-manifest-key", k1)
	require.NoError(t, err, "the resume the sync named completes it: %s", out)
	vs := encryptedVersions(t, e, prefix)
	require.Len(t, vs, 2, "the resume records the sync's version")
	var v2 *manifest.Manifest
	for _, v := range vs {
		if v.UploadID == r.id {
			v2 = v
		}
	}
	require.NotNil(t, v2, "the resume records the sync's version")
	assert.Equal(t, v1[0].UploadID, v2.PreviousManifestID, "built on v1")
	assert.Len(t, v2.Files, interruptedFiles, "with every file the sync found changed")
	assert.False(t, resume.StateExists(r.id), "the completed upload's resume state is removed")
}
