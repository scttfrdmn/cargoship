//go:build integration

package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestUpload_ResumeRefusesAddedEncryption pins #1527 for `upload --resume`: an
// upload started without a KMS key, resumed with --kms-key-id (or with
// --encrypt-manifest as well), took the key, so the chunks stored before the
// resume and after it were encrypted differently within one upload. The resume
// is now a usage error that stores nothing.
func TestUpload_ResumeRefusesAddedEncryption(t *testing.T) {
	e := newUploadEmulator(t)
	src := smallTree(t)
	const key = "arn:aws:kms:us-west-2:111122223333:key/cargoship-test-1527"

	for i, args := range [][]string{
		{"--kms-key-id", key},
		{"--kms-key-id", key, "--encrypt-manifest"},
	} {
		prefix := "resume-enc-" + string(rune('a'+i))
		e.saveInterruptedState(t, src, prefix, "20261204-enc1527"+string(rune('a'+i)), resume.TransferModeChunked)
		_, err := e.upload(t, src, prefix, append([]string{"--resume"}, args...)...)
		require.Error(t, err, "%v", args)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v: %v", args, err)
		assert.Contains(t, err.Error(), "--force-restart", "%v", args)
		assert.Empty(t, e.keys(t, prefix), "%v: a refused resume must store nothing", args)
	}
}
