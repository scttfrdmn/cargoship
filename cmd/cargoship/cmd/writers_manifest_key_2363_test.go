package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUpload_TrustManifestKeyNeedsIncremental pins the #2363 review's fifth
// finding: --trust-manifest-key shapes only the chain --incremental builds
// on, as --trust-plaintext-manifest does, so without --incremental it is
// refused as a usage error, as its sibling is. It was accepted and ignored.
func TestUpload_TrustManifestKeyNeedsIncremental(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test\n"), 0o600))
	configHome(t, "") // a fake S3 endpoint, so nothing reaches AWS
	out, err := runRootAll(t, "upload", src, "s3://b/p", "--ignore-budget",
		"--trust-manifest-key", "arn:aws:kms:us-west-2:111122223333:key/two")
	require.Error(t, err, out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "--trust-manifest-key applies only with --incremental")
}
