package cmd

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/dustin/go-humanize"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// archiveFormat is the part of a PipelineConfig that decides what an archive
// records and how it is stored: the fields pipeline.DefaultUploadConfig sets.
type archiveFormat struct {
	UseRealS3, EnableManifest, FileChecksums, EnableMultiPrefix bool
	FrameSize, S3PartSize                                       int64
	CompressionLevel, WorkersPerPrefix                          int
}

func archiveFormatOf(c *pipeline.PipelineConfig) archiveFormat {
	return archiveFormat{
		UseRealS3: c.UseRealS3, EnableManifest: c.EnableManifest, FileChecksums: c.FileChecksums,
		EnableMultiPrefix: c.EnableMultiPrefix, FrameSize: c.FrameSize, S3PartSize: c.S3PartSize,
		CompressionLevel: c.CompressionLevel, WorkersPerPrefix: c.WorkersPerPrefix,
	}
}

// TestPipelineConfigParity pins #1038: with default flags, every command that
// writes an archive records the same things. create upload and migrate used to
// record no per-file checksums and no frame index, and sync no frame index,
// because each built its own PipelineConfig literal. create upload and migrate
// are covered end to end by their integration tests, and upload's closure by
// its flag defaults below.
func TestPipelineConfigParity(t *testing.T) {
	want := archiveFormatOf(pipeline.DefaultUploadConfig())
	assert.Equal(t, archiveFormat{
		UseRealS3: true, EnableManifest: true, FileChecksums: true, EnableMultiPrefix: true,
		FrameSize: pipeline.DefaultFrameSize, S3PartSize: pipeline.DefaultUploadPartSize, WorkersPerPrefix: 2,
	}, want, "the shared defaults")

	// sync with its default flags: --no-file-checksums=false.
	assert.Equal(t, want, archiveFormatOf(newSyncPipelineConfig(syncPipelineParams{fileChecksums: true})), "sync")
	// A resume whose state predates recorded settings gets the upload defaults (#1011).
	assert.Equal(t, want, archiveFormatOf(newResumePipelineConfig(&resume.UploadState{UploadID: "u"}, &s3.Client{}, nil, io.Discard)), "resume")

	// upload builds its config in its RunE closure from DefaultUploadConfig (the
	// guard below), then sets these from flags; their defaults must agree.
	up := NewUploadCmd()
	frame, err := humanize.ParseBytes(up.Flags().Lookup("frame-size").DefValue)
	require.NoError(t, err)
	assert.Equal(t, want.FrameSize, int64(frame), "upload --frame-size default")
	assert.Equal(t, "false", up.Flags().Lookup("no-file-checksums").DefValue, "upload --no-file-checksums default")
	assert.Equal(t, "false", NewSyncCmd().Flags().Lookup("no-file-checksums").DefValue, "sync --no-file-checksums default")
}

// TestNoPipelineConfigLiterals keeps #1038 fixed: a command that builds a
// PipelineConfig literal instead of starting from pipeline.DefaultUploadConfig
// gets Go's zero value for every default it forgets.
func TestNoPipelineConfigLiterals(t *testing.T) {
	for _, dir := range []string{".", filepath.Join("..", "..", "..", "pkg", "migration")} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		require.NoError(t, err)
		require.NotEmpty(t, files, dir)
		for _, path := range files {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			require.NoError(t, err)
			ast.Inspect(f, func(n ast.Node) bool {
				lit, ok := n.(*ast.CompositeLit)
				if !ok {
					return true
				}
				if sel, ok := lit.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "PipelineConfig" {
					t.Errorf("%s builds a pipeline.PipelineConfig literal; start from pipeline.DefaultUploadConfig() (#1038)", path)
				}
				return true
			})
		}
	}
}
