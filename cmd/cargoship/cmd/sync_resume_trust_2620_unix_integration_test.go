//go:build integration && unix

package cmd

import (
	"crypto/rand"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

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

// keyMovedSync writes a dataset under prefix whose versions move to a new
// KMS key, and interrupts the sync that moves it. v0 (first.txt and
// second.txt) and v1 (second.txt changed) are sealed under K1, and the sync
// to v2, with --kms-key-id K2 --trust-manifest-key K1, adds three chunks of
// files and is stopped by SIGINT with two left to store. first.txt is
// unchanged since v0, so v2's plan takes it from the chain below v1.
func keyMovedSync(t *testing.T, e *uploadEmulator, prefix string) (k1 string, r signalledRun) {
	t.Helper()
	k1, k2 := e.newKey(t), e.newKey(t)
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "first.txt"), []byte("cargoship-test 2620 first\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(src, "second.txt"), []byte("cargoship-test 2620 second\n"), 0o600))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k1, "--encrypt-manifest"))
	require.NoError(t, os.WriteFile(filepath.Join(src, "second.txt"), []byte("cargoship-test 2620 second, changed\n"), 0o600))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k1, "--encrypt-manifest"))
	require.Len(t, encryptedVersions(t, e, prefix), 2)
	for i := 0; i < interruptedFiles; i++ {
		buf := make([]byte, 4<<10)
		_, err := rand.Read(buf)
		require.NoError(t, err)
		copy(buf, fmt.Sprintf("cargoship-test 2620 %04d\n", i))
		require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("f%04d.dat", i)), buf, 0o600))
	}
	r = e.signalledSync(t, src, prefix, prefix, syscall.SIGINT,
		"--kms-key-id", k2, "--encrypt-manifest", "--trust-manifest-key", k1)
	require.Error(t, r.err, r.out)
	require.Equal(t, ExitInterrupted, ExitCode(r.err), "%v", r.err)
	require.True(t, resume.StateExists(r.id))
	return k1, r
}

// recordedVersion returns the version upload id recorded under prefix.
func recordedVersion(t *testing.T, e *uploadEmulator, prefix, id string) *manifest.Manifest {
	t.Helper()
	for _, v := range encryptedVersions(t, e, prefix) {
		if v.UploadID == id {
			return v
		}
	}
	t.Fatalf("upload %s recorded no version under %s", id, prefix)
	return nil
}

// TestResume_TrustsTheChainItReplansOn pins #2620 review finding 1: the
// trust `cargoship resume --trust-manifest-key` takes reached resumeGuards'
// judgment of the version the upload builds on, but not replanResume's. Its
// store judged the chain below that version with no trust, refused v0, sealed
// under K1, and fell back to the version's own files: it warned that the
// files unchanged since v0 are uploaded again, and stored first.txt again.
func TestResume_TrustsTheChainItReplansOn(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	const prefix = "resume-trust-chain-2620"
	k1, r := keyMovedSync(t, e, prefix)

	useEndpoint(t, substrateURL)
	out, err := runResumeCmd(t, r.id, "--trust-manifest-key", k1)
	require.NoError(t, err, out)
	assert.NotContains(t, out, "are unchanged since a version before upload",
		"the replan judges the chain with the trust the resume was given")
	v2 := recordedVersion(t, e, prefix, r.id)
	assert.Len(t, v2.Files, interruptedFiles, "first.txt, unchanged since v0, isn't stored again")
	assert.False(t, resume.StateExists(r.id))
}

// signalledResume runs `cargoship resume ID ARGS...` through an endpoint that
// holds every chunk write after the first, and sends SIGINT once one is held.
func signalledResume(t *testing.T, id string, args ...string) (string, error) {
	t.Helper()
	endpoint, hold, release := holdingEndpointVia(t, http.DefaultTransport)
	useEndpoint(t, endpoint)
	keep := make(chan os.Signal, 1) // without it, the SIGINT ends the test binary
	signal.Notify(keep, syscall.SIGINT)
	defer signal.Stop(keep)
	done := make(chan signalledRun, 1)
	go func() {
		out, err := runResumeCmd(t, append([]string{id}, args...)...)
		done <- signalledRun{out: out, err: err}
	}()
	require.Eventually(t, func() bool { return hold.heldRequests() > 0 }, 60*time.Second, 20*time.Millisecond,
		"the resume must store a chunk, with another to hold")
	require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGINT))
	var got signalledRun
	select {
	case got = <-done:
	case <-time.After(30 * time.Second):
		release()
		got = <-done
		t.Fatalf("the resume didn't stop on SIGINT, and ran on to %v\n%s", got.err, got.out)
	}
	release()
	return got.out, got.err
}

// TestResume_InterruptedNamesItsOwnTrust pins #2620 review finding 2: a
// `cargoship resume U --trust-manifest-key K1` that a signal stopped said to
// run `cargoship resume U` to continue it, without the flag, and that
// command refuses the version sealed under K1. It names the flag now, and
// the command it names completes the upload.
func TestResume_InterruptedNamesItsOwnTrust(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	const prefix = "resume-trust-interrupted-2620"
	k1, r := keyMovedSync(t, e, prefix)

	out, err := signalledResume(t, r.id, "--trust-manifest-key", k1)
	require.Error(t, err, out)
	assert.Equal(t, ExitInterrupted, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "run `cargoship resume "+r.id+" --trust-manifest-key "+k1+"` to continue it",
		"the interrupted resume names the trust it was run with")
	require.True(t, resume.StateExists(r.id))

	useEndpoint(t, substrateURL)
	out, err = runResumeCmd(t, r.id, "--trust-manifest-key", k1)
	require.NoError(t, err, "the command it names completes the upload: %s", out)
	assert.False(t, resume.StateExists(r.id))
}
