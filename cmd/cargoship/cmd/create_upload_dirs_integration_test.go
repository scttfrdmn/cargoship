//go:build integration

package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// runCreateUploadDirs runs `cargoship create upload DIRS... ARGS...` in-process
// against the emulator bucket.
func runCreateUploadDirs(t *testing.T, e *uploadEmulator, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	c := NewCreatePipelineCmd()
	c.SetArgs(append(args, "--bucket", e.bucket, "--region", testRegion, "--quiet", "--progress-format", "text", "--workers", "2"))
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	err := c.Execute()
	return out.String(), err
}

// storedManifests returns every final manifest stored under prefix.
func storedManifests(t *testing.T, e *uploadEmulator, prefix string) []*manifest.Manifest {
	t.Helper()
	var ms []*manifest.Manifest
	for _, k := range e.keys(t, prefix) {
		if !strings.HasSuffix(k, "/"+manifest.ManifestFileNameGZ) {
			continue
		}
		parts := strings.Split(k, "/")
		m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, parts[len(parts)-2])
		require.NoError(t, err, "manifest %s", k)
		ms = append(ms, m)
	}
	return ms
}

// TestCreateUpload_EachDirIsItsOwnUpload is the #1017 regression. `create
// upload dirA dirB` ran one Pipeline twice; its channels are single-use, so the
// second Run panicked ("close of closed channel"), and its SourcePath was dirA's,
// so dirB's files fell outside it. Each directory is now uploaded by its own
// pipeline, with its own upload ID and manifest.
func TestCreateUpload_EachDirIsItsOwnUpload(t *testing.T) {
	e := newUploadEmulator(t)
	var dirs []string
	for _, name := range []string{"dir-a", "dir-b"} {
		d := filepath.Join(t.TempDir(), name)
		require.NoError(t, os.MkdirAll(d, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(d, name+".txt"), []byte("cargoship-test create upload "+name+"\n"), 0o600))
		dirs = append(dirs, d)
	}
	prefix := "create-1017"
	out, err := runCreateUploadDirs(t, e, dirs[0], dirs[1], "--prefix", prefix)
	require.NoError(t, err, out)

	ms := storedManifests(t, e, prefix)
	require.Len(t, ms, 2, "one upload, and one manifest, per directory")
	ids := map[string]bool{}
	var sources []string
	for _, m := range ms {
		ids[m.UploadID] = true
		sources = append(sources, filepath.Base(m.SourcePath))
		require.Len(t, m.Files, 1, "upload %s", m.UploadID)
		assert.Equal(t, filepath.Base(m.SourcePath)+".txt", filepath.Base(m.Files[0].Path),
			"upload %s of %s holds another directory's file", m.UploadID, m.SourcePath)
	}
	assert.Len(t, ids, 2, "each directory gets its own upload ID")
	sort.Strings(sources)
	assert.Equal(t, []string{"dir-a", "dir-b"}, sources)
}
