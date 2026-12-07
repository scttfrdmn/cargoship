//go:build integration

package cmd

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// infoJSON runs `info --json` on url and returns its stdout and stderr apart.
func infoJSON(t *testing.T, url string) (stdout, stderr string, err error) {
	t.Helper()
	c := NewInfoCmd()
	c.SetArgs([]string{url, "--json", "--region", testRegion})
	c.SilenceUsage = true
	stderr = captureStderr(t, func() {
		stdout = captureStdout(t, func() { err = c.Execute() })
	})
	return stdout, stderr, err
}

// TestInfoJSON_WarnsOfMixedSourceRoots pins #1827's info --json item: `info`
// and `list --json` warn about a dataset whose files don't share one source
// root (#1713), and `info --json`, which didn't resolve the chain, said
// nothing. It now warns on stderr, so its stdout is still the version's
// manifest as stored. A chain that can't be resolved says so there, and
// doesn't fail it, as before.
func TestInfoJSON_WarnsOfMixedSourceRoots(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "mixed-info-json-1827"
	m1, m2 := e.mixedChain(t, prefix, false)
	url := func(id string) string { return "s3://" + e.bucket + "/" + prefix + "/uploads/" + id }
	manifestOf := func(t *testing.T, stdout string) *manifest.Manifest {
		t.Helper()
		var m manifest.Manifest
		require.NoError(t, json.Unmarshal([]byte(stdout), &m), "stdout is the manifest alone:\n%s", stdout)
		return &m
	}

	t.Run("a chain of two roots", func(t *testing.T) {
		stdout, stderr, err := infoJSON(t, url(m2.UploadID))
		require.NoError(t, err, stderr)
		assert.Equal(t, m2.UploadID, manifestOf(t, stdout).UploadID)
		assert.Contains(t, stderr, "records 2 source roots", "info --json says what info says")
		assert.Contains(t, stderr, m1.SourcePath)
		assert.Contains(t, stderr, m2.SourcePath)
	})

	t.Run("one root", func(t *testing.T) {
		stdout, stderr, err := infoJSON(t, url(m1.UploadID))
		require.NoError(t, err, stderr)
		assert.Equal(t, m1.UploadID, manifestOf(t, stdout).UploadID)
		assert.NotContains(t, stderr, "source root", "v1 alone has one root")
	})

	t.Run("a compacted chain of two roots", func(t *testing.T) {
		const prefix = "mixed-info-json-1827-compacted"
		m1, m2 := e.mixedChain(t, prefix, false)
		compacted := manifest.MergeChain([]*manifest.Manifest{m2, m1})
		compacted.PreviousManifestID, compacted.SyncType = "", manifest.SyncTypeFull
		require.NoError(t, compacted.UploadToS3(ctx, e.s3, true))

		stdout, stderr, err := infoJSON(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+m2.UploadID)
		require.NoError(t, err, stderr)
		assert.Equal(t, m2.UploadID, manifestOf(t, stdout).UploadID)
		assert.Contains(t, stderr, "aren't under the source root", "info --json says what info says")
	})

	t.Run("a chain that can't be resolved", func(t *testing.T) {
		const prefix = "mixed-info-json-1827-broken"
		m1, m2 := e.mixedChain(t, prefix, false)
		var gone []string
		for _, k := range e.keysUnder(t, prefix, m1.UploadID) {
			if isFinalManifestName(k[strings.LastIndex(k, "/")+1:]) {
				gone = append(gone, k)
			}
		}
		require.NotEmpty(t, gone)
		e.deleteKeys(t, gone...)

		stdout, stderr, err := infoJSON(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+m2.UploadID)
		require.NoError(t, err, "info --json prints the version's own manifest, as before:\n%s", stderr)
		assert.Equal(t, m2.UploadID, manifestOf(t, stdout).UploadID)
		assert.Contains(t, stderr, "isn't checked", "and says it couldn't check the roots")
	})
}
