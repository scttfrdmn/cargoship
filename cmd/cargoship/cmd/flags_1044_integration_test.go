//go:build integration

package cmd

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// plantLargeFiles writes files whose average size (>5 MiB) keeps the automatic
// choice off the direct path, so only a forced direct mode takes it.
func plantLargeFiles(t *testing.T, tag string) string {
	t.Helper()
	src := t.TempDir()
	for i := 0; i < 2; i++ {
		body := []byte(strings.Repeat(fmt.Sprintf("cargoship-test %s file %d ", tag, i), 250_000))
		require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("f%d.dat", i)), body, 0o600))
	}
	return src
}

// TestUpload_DirectUploadFalseIsNotForced pins #1044: --direct-upload=false and
// --force-direct-upload=false forced direct mode, because the config read
// Changed() rather than the flag's value.
func TestUpload_DirectUploadFalseIsNotForced(t *testing.T) {
	e := newUploadEmulator(t)
	for _, flag := range []string{"--direct-upload=false", "--force-direct-upload=false"} {
		t.Run(flag, func(t *testing.T) {
			prefix := "direct-false-" + strings.TrimPrefix(strings.SplitN(flag, "=", 2)[0], "--")
			out, err := e.upload(t, plantLargeFiles(t, prefix), prefix, flag)
			require.NoError(t, err, out)
			keys := e.keys(t, prefix)
			require.NotEmpty(t, keys)
			for _, k := range keys {
				assert.NotContains(t, k, "/files/", "%s stored %s as a direct-mode object", flag, k)
			}
		})
	}
}

// TestSync_ShardCountOutOfRangeIsUsage pins #1044: sync --shard-count -1
// panicked (makeslice) and 0 or 101 were accepted although the help says 1-100.
func TestSync_ShardCountOutOfRangeIsUsage(t *testing.T) {
	e := newUploadEmulator(t)
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test sync shard count\n"), 0o600))
	for _, n := range []string{"0", "101", "-1"} {
		t.Run(n, func(t *testing.T) {
			var out bytes.Buffer
			c := NewSyncCmd()
			c.SetArgs([]string{src, "s3://" + e.bucket + "/sync-shards-" + n, "--region", testRegion, "--quiet", "--shard-count", n})
			c.SetOut(&out)
			c.SetErr(&out)
			err := c.Execute()
			require.Error(t, err, "sync --shard-count %s was accepted", n)
			assert.Equal(t, ExitUsage, ExitCode(err), "sync --shard-count %s: %v", n, err)
		})
	}
}

// TestUpload_ShardCountOutOfRangeIsUsage pins #1044: upload rejected 33 with a
// plain error (exit 1) and a message that disagreed with what it accepted.
func TestUpload_ShardCountOutOfRangeIsUsage(t *testing.T) {
	e := newUploadEmulator(t)
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test upload shard count\n"), 0o600))
	for _, n := range []string{"33", "-1"} {
		t.Run(n, func(t *testing.T) {
			_, err := e.upload(t, src, "upload-shards-"+n, "--shard-count", n)
			require.Error(t, err)
			assert.Equal(t, ExitUsage, ExitCode(err), "upload --shard-count %s: %v", n, err)
		})
	}
}

// TestUpload_TagNeedsProject pins #1044: --tag only labels the cost record that
// --project writes, so without --project it was accepted and silently dropped.
// It now says so. It still uploads: the DVC remote passes its tags on every push.
func TestUpload_TagNeedsProject(t *testing.T) {
	e := newUploadEmulator(t)
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test upload tag\n"), 0o600))
	out, err := e.upload(t, src, "tag-no-project", "--tag", "user=someone")
	require.NoError(t, err, out)
	assert.Contains(t, out, "--tag has no effect without --project", "--tag without --project was silently ignored")
}

// TestUpload_StagingTransporterSaysItIsBasic pins #1044: --transporter staging
// and adaptive behaved exactly like basic (and --disable-staging did nothing)
// while the output claimed "Adaptive Staging: enabled".
func TestUpload_StagingTransporterSaysItIsBasic(t *testing.T) {
	e := newUploadEmulator(t)
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test upload transporter\n"), 0o600))
	for _, tr := range []string{"staging", "adaptive"} {
		t.Run(tr, func(t *testing.T) {
			out, err := e.upload(t, src, "transporter-"+tr, "--transporter", tr)
			require.NoError(t, err, out)
			assert.Contains(t, out, "--transporter "+tr+" is deprecated", "no notice that %s is basic", tr)
		})
	}
}
