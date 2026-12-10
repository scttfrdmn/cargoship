package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	s3pkg "github.com/scttfrdmn/cargoship/pkg/aws/s3"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestGlacierPreflight_RefusesBeforeAnyRetrieval pins #2128 on every
// platform. Two files that restore to one path under --flatten refuse the
// whole restore before anything is written (#908), but only when the
// extractor ran, so a restore from Glacier requested, and paid for, each
// chunk's retrieval first, and waited on them, or saved a job. The
// pre-flight restore and browse take refuses it now, with the extractor's
// error, before any retrieval is requested. It doesn't make the destination
// that isn't there yet. A dry run doesn't ask, as the check probes the
// destination with files, and a restore whose chunks are all readable runs
// the extractor at once, which refuses it the same way.
func TestGlacierPreflight_RefusesBeforeAnyRetrieval(t *testing.T) {
	m := &manifest.Manifest{Version: manifest.ManifestVersion, Bucket: "b", SourcePath: "/src",
		Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: "c0.tar.zst"}, {ID: 1, S3Key: "c1.tar.zst"}},
		Files: []manifest.FileEntry{
			{Path: "/src/a/config.txt", Size: 1, ChunkID: 0, S3Key: "c0.tar.zst"},
			{Path: "/src/b/config.txt", Size: 1, ChunkID: 1, S3Key: "c1.tar.zst"},
		}}
	targets := []string{"/src/a/config.txt", "/src/b/config.txt"}
	const collided = "refusing to restore: 1 output path collision(s), so a file would be silently lost"

	for _, tc := range []struct {
		name                     string
		dryRun, wait, accessible bool
		refused                  bool
	}{
		{name: "left waiting on its retrievals", refused: true},
		{name: "one that waits", wait: true, refused: true},
		{name: "a dry run", dryRun: true},
		{name: "one that runs now", accessible: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			se := manifest.NewSelectiveExtractor(m, nil, 0).SetFlatten(true)
			client := &retrievalsS3{accessible: tc.accessible}
			gr := s3pkg.NewGlacierRestorer(client, 0)
			top := t.TempDir()
			dest := filepath.Join(top, "out")
			var out bytes.Buffer
			plan, err := glacierPreflight(context.Background(), &out, gr, "b", restoreRun{se: se, targets: targets,
				destDir: dest, dryRun: tc.dryRun, wait: tc.wait}, s3pkg.RestoreTierStandard, 0)
			if err == nil && !tc.dryRun {
				require.NoError(t, requestGlacierRestores(context.Background(), gr, "b", plan.report, s3pkg.RestoreTierStandard))
			}
			entries, rerr := os.ReadDir(top)
			require.NoError(t, rerr)
			assert.Empty(t, entries, "the destination isn't made")
			if !tc.refused {
				require.NoError(t, err)
				if !tc.accessible && !tc.dryRun {
					assert.NotEmpty(t, client.requested)
				}
				return
			}
			require.Error(t, err)
			// #2128 review: as BatchRestore's refusal is given, and saying
			// what the cost cap's refusal says.
			assert.True(t, strings.HasPrefix(err.Error(), "restore failed: "+collided), err.Error())
			assert.True(t, strings.HasSuffix(err.Error(), " (no retrieval was requested)"), err.Error())
			assert.Empty(t, client.requested, "no retrieval is requested")
		})
	}
}
