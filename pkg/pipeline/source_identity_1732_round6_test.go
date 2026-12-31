package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPipeline_EachRunHasItsOwnSMBMounts pins where the #1732 security
// review's round 6 keeps the record of a run's SMB mounts: Pipeline.Run makes
// one, and hands it to the scan and to the archiver's reads, which judge a
// file's identity alike on it. A later run, as the next `ghostship run`
// cycle in the same process is, makes another, so it reads the mounts again.
func TestPipeline_EachRunHasItsOwnSMBMounts(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "x.txt"), []byte("cargoship-test 1732 run\n"), 0o600))
	var runs []*smbMounts
	for i := 0; i < 2; i++ {
		p, err := NewPipeline(&PipelineConfig{ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
			S3Bucket: "test-bucket", SourcePath: src})
		require.NoError(t, err)
		result, err := runClosed(context.Background(), p, src)
		require.NoError(t, err)
		require.True(t, result.Success, "%v", result.Errors)
		require.NotNil(t, p.scanner)
		require.NotNil(t, p.archiver)
		require.NotNil(t, p.scanner.config.mounts, "the scan reads identities on the run's mounts")
		assert.Same(t, p.scanner.config.mounts, p.archiver.config.mounts, "and the archiver's reads on the same")
		runs = append(runs, p.scanner.config.mounts)
	}
	assert.NotSame(t, runs[0], runs[1], "each run looks its mounts up again")
}
