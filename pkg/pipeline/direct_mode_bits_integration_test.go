//go:build integration

package pipeline

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestDirectUpload_RestoresPermissionBits pins #1241. A direct-mode upload
// recorded no file mode, and its objects have no tar header, so every file
// restored 0644: a 0600 key came back world-readable and a 0755 script lost its
// execute bit. Chunked uploads have restored the archived mode since #974.
//
// Put, Get, List and Delete only, so it runs against the emulator and on the
// real-AWS lane alike.
func TestDirectUpload_RestoresPermissionBits(t *testing.T) {
	client, bucket, region := directNamespaceClient(t)
	ctx := context.Background()

	src := t.TempDir()
	modes := map[string]os.FileMode{
		"sub/key.pem": 0o600,
		"run.sh":      0o755,
		"plain.txt":   0o644,
		"setuid.bin":  os.ModeSetuid | 0o755, // restored without the setuid bit
	}
	for rel, mode := range modes {
		p := filepath.Join(src, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
		require.NoError(t, os.WriteFile(p, []byte("cargoship-test "+rel+"\n"), 0o600))
		require.NoError(t, os.Chmod(p, mode)) // not subject to the umask
	}

	prefix := fmt.Sprintf("direct-mode-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	p, err := NewPipeline(&PipelineConfig{
		ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
		S3Bucket: bucket, S3Prefix: prefix, S3Region: region,
		UseRealS3: true, S3Client: client, S3PartSize: 5 * 1024 * 1024,
		UploadID: uploadID, EnableManifest: true, EnablePartialManifest: true,
		SourcePath: src, FileChecksums: true, ForceDirectUpload: true,
		EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 1,
	})
	require.NoError(t, err)
	r, err := runClosed(ctx, p, src)
	require.NoError(t, err)
	require.True(t, r.Success, "errors: %v", r.Errors)

	m, err := manifest.DownloadFromS3(ctx, client, bucket, prefix, uploadID)
	require.NoError(t, err)
	require.Len(t, m.Files, len(modes))
	targets := make([]string, 0, len(m.Files))
	for _, f := range m.Files {
		require.Zero(t, f.ChunkID, "%s must be a direct object", f.Path)
		targets = append(targets, f.Path)
	}

	out := t.TempDir()
	stats, err := manifest.NewSelectiveExtractor(m, client, 0).BatchRestore(ctx, targets, out)
	require.NoError(t, err)
	require.Zero(t, stats.Failed)

	if runtime.GOOS == "windows" {
		t.Skip("Windows has no Unix permission bits to restore")
	}
	byBase := indexFilesByBase(t, out)
	for rel, mode := range modes {
		path, ok := byBase[filepath.Base(rel)]
		require.True(t, ok, "%s was not restored", rel)
		fi, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, (mode & os.ModePerm).String(), fi.Mode().String(),
			"%s must restore with its source permission bits, without setuid, setgid or sticky", rel)
	}
}
