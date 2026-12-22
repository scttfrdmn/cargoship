package cmd

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	s3pkg "github.com/scttfrdmn/cargoship/pkg/aws/s3"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// rootRefusingTargets is keyTargets, with a file of a compacted version's
// root whose read couldn't check it among its targets (#2689 review, 2).
type rootRefusingTargets struct {
	keyTargets
	err error
}

func (r rootRefusingTargets) CompactedRootErr([]string) error { return r.err }

// headCountingS3 is frozenS3, counting its HEADs.
type headCountingS3 struct {
	frozenS3
	heads int
}

func (f *headCountingS3) HeadObject(ctx context.Context, in *s3.HeadObjectInput, opts ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	f.heads++
	return f.frozenS3.HeadObject(ctx, in, opts...)
}

// TestGlacierPreflight_RefusesAFileItCantTellIsTheDatasets pins #2689
// review, 2, for restore and browse: their pre-flight refuses a restore of a
// file of a compacted version's root that the read couldn't check, with the
// read's error, before it HEADs anything, and requests nothing.
func TestGlacierPreflight_RefusesAFileItCantTellIsTheDatasets(t *testing.T) {
	denied := errors.New("list s3://b/x/y/uploads/: AccessDenied")
	client := &headCountingS3{}
	run := restoreRun{se: rootRefusingTargets{err: denied}, targets: []string{"a.tar.zst"}}
	_, err := glacierPreflight(context.Background(), io.Discard, s3pkg.NewGlacierRestorer(client, 0), "b", run,
		s3pkg.RestoreTierStandard, 0)
	require.ErrorIs(t, err, denied)
	assert.Contains(t, err.Error(), "restore failed: ")
	assert.Contains(t, err.Error(), "nothing was read, and no retrieval was requested")
	assert.Zero(t, client.heads, "HEADs")
	assert.Zero(t, client.restores, "retrievals")
}

// TestCompactedRootErr_NoneForAManifestWithNoSuchFile: verify's check finds
// nothing to refuse in a manifest whose files are its own.
func TestCompactedRootErr_NoneForAManifestWithNoSuchFile(t *testing.T) {
	m := &manifest.Manifest{Version: "2.2", UploadID: "v2", DatasetID: "v1", Prefix: "x//y", SourcePath: "/src",
		Files: []manifest.FileEntry{{Path: "/src/a.txt", S3Key: "x//y/uploads/v2/files/a.txt"}}}
	require.NoError(t, compactedRootErr(m, "x//y"))
}

// TestTagDataObject_NeverTagsACompactedRootFile pins #2689 review, 3, for
// lifecycle: a file of a compacted version's root is never tagged, and the
// refusal says why, without reading it.
func TestTagDataObject_NeverTagsACompactedRootFile(t *testing.T) {
	o := dataObject{key: "x/y/uploads/v1/files/data.bin", cleaned: true, own: true, root: true}
	tagged, err := tagDataObject(context.Background(), nil, nil, "b", o, false)
	require.Error(t, err)
	assert.False(t, tagged)
	assert.Contains(t, err.Error(), "not tagged at x/y/uploads/v1/files/data.bin")
	assert.Contains(t, err.Error(), "dataset root of a version a prune before v0.52.0 compacted")
	assert.NotContains(t, err.Error(), "shaped like an upload's chunk")
}
