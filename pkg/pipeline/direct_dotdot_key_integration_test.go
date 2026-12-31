//go:build integration

package pipeline

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// dotDotNamedFixture is a tree with directories whose names start with "..",
// the layout of a Kubernetes ConfigMap or Secret mount. Every file has the same
// size and its own bytes, so a restore that returns another file's object is
// caught by content even when no checksum is recorded.
var dotDotNamedFixture = map[string]string{
	"x.txt":        "cargoship-test x.txt ...................\n",
	"..data/x.txt": "cargoship-test ..data/x.txt ............\n",
	"..2026_01/y":  "cargoship-test ..2026_01/y .............\n",
	"y":            "cargoship-test y .......................\n",
}

// TestDirectUpload_DotDotNamedDirsKeepTheirOwnKeys pins #1335. buildS3Key took
// any relative path starting with ".." for one outside the source root, so
// ..data/x.txt fell back to its basename and was stored at the key x.txt has.
// The second PUT overwrote the first while the upload reported success; restore
// then failed a checksum or, with --no-file-checksums and equal sizes, returned
// the wrong file's bytes without a word.
func TestDirectUpload_DotDotNamedDirsKeepTheirOwnKeys(t *testing.T) {
	sizes := map[int]bool{}
	for _, body := range dotDotNamedFixture {
		sizes[len(body)] = true
	}
	require.Len(t, sizes, 1, "the fixture's files must all be the same size")

	for _, tc := range []struct {
		name      string
		checksums bool
	}{
		{"file checksums", true},
		{"no file checksums", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, bucket, region := directNamespaceClient(t)
			ctx := context.Background()
			src := t.TempDir()
			for rel, body := range dotDotNamedFixture {
				p := filepath.Join(src, filepath.FromSlash(rel))
				require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
				require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
			}
			prefix := fmt.Sprintf("direct-dotdot-%d", time.Now().UnixNano())
			uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
			p, err := NewPipeline(&PipelineConfig{
				ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
				S3Bucket: bucket, S3Prefix: prefix, S3Region: region,
				UseRealS3: true, S3Client: client, S3PartSize: 5 * 1024 * 1024,
				UploadID: uploadID, EnableManifest: true, EnablePartialManifest: true,
				SourcePath: src, FileChecksums: tc.checksums, ForceDirectUpload: true,
				EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 1,
			})
			require.NoError(t, err)
			r, err := runClosed(ctx, p, src)
			require.NoError(t, err)
			require.True(t, r.Success, "errors: %v", r.Errors)

			m, err := manifest.DownloadFromS3(ctx, client, bucket, prefix, uploadID)
			require.NoError(t, err)
			require.Len(t, m.Files, len(dotDotNamedFixture))
			filesBase := fmt.Sprintf("%s/uploads/%s/files/", prefix, uploadID)
			keys := map[string]string{}
			targets := make([]string, 0, len(m.Files))
			for _, f := range m.Files {
				rel := filepath.ToSlash(manifest.RelativeToSource(m.SourcePath, f.Path))
				assert.Equal(t, filesBase+rel, f.S3Key, "%s must be stored under its own relative path", rel)
				if other, dup := keys[f.S3Key]; dup {
					t.Errorf("%s and %s share the object %s", other, rel, f.S3Key)
				}
				keys[f.S3Key] = rel
				targets = append(targets, f.Path)
			}

			out := t.TempDir()
			stats, err := manifest.NewSelectiveExtractor(m, client, 0).BatchRestore(ctx, targets, out)
			require.NoError(t, err)
			require.Zero(t, stats.Failed, "every file must restore: %v", stats.Errors)
			for rel, want := range dotDotNamedFixture {
				got, err := os.ReadFile(filepath.Join(out, filepath.FromSlash(rel)))
				require.NoError(t, err, "%s was not restored", rel)
				assert.Equal(t, want, string(got), "%s must restore its own bytes", rel)
			}
		})
	}
}
