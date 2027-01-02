//go:build integration

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestReaders_AChainOfTwoSourceRootsIsLoud pins the read side of #1713. v1
// uploads directory A (x.txt, y.txt); v2, from directory B (the same x.txt, a
// changed y.txt), is an incremental version on v1, as `upload --incremental
// --prev-manifest` from another directory made one before the upload side
// refused it. The chain merges files by their whole path and takes v2's root,
// so a restore of v2 wrote A's files under A's whole path, and A's y.txt,
// which v2 replaced, came back beside B's. It did so silently. restore now
// refuses such a chain unless --allow-mixed-roots, and restore, list and
// verify say which versions record which root.
func TestReaders_AChainOfTwoSourceRootsIsLoud(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "mixed-roots-1713"
	a, b := filepath.Join(t.TempDir(), "A"), filepath.Join(t.TempDir(), "B")
	for dir, y := range map[string]string{a: "cargoship-test 1713 y, v1\n", b: "cargoship-test 1713 y, v2\n"} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "x.txt"), []byte("cargoship-test 1713 x\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "y.txt"), []byte(y), 0o600))
	}

	out, err := e.upload(t, a, prefix)
	require.NoError(t, err, out)
	v1 := e.newUploadID(t, prefix)
	first, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
	require.NoError(t, err)
	const v2 = "20261205-1713000000000002"
	e.incrementalUpload(t, b, prefix, v2, func(cfg *pipeline.PipelineConfig) {
		cfg.SyncType, cfg.PreviousUploadID = manifest.SyncTypeIncremental, v1
		cfg.IncludeOnlyFiles = []string{"y.txt"}
		cfg.DatasetID, cfg.VersionOrdinal = first.DatasetID, 2
	})
	m2, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v2)
	require.NoError(t, err)
	require.Equal(t, v1, m2.PreviousManifestID)
	require.NotEqual(t, first.SourcePath, m2.SourcePath, "the two versions record different roots")

	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2
	loud := func(t *testing.T, what, out string) {
		t.Helper()
		assert.Contains(t, out, "source roots", "%s says the chain has two roots:\n%s", what, out)
		assert.Contains(t, out, first.SourcePath+": "+v1, "%s names v1 and its root:\n%s", what, out)
		assert.Contains(t, out, m2.SourcePath+": "+v2, "%s names v2 and its root:\n%s", what, out)
	}

	dest := t.TempDir()
	out, err = runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
	if assert.Error(t, err, "restore wrote a chain of two roots without a word:\n%s", out) {
		t.Logf("%s%v", out, err)
		assert.ErrorContains(t, err, "--allow-mixed-roots")
		assert.ErrorContains(t, err, first.SourcePath)
		assert.ErrorContains(t, err, m2.SourcePath)
	}
	entries, rerr := os.ReadDir(dest)
	require.NoError(t, rerr)
	assert.Empty(t, entries, "a refused restore writes nothing")
	loud(t, "restore", out)

	out, err = runOut(t, NewListCmd(), url, "--region", testRegion)
	require.NoError(t, err, out)
	loud(t, "list", out)

	out, err = runOut(t, NewVerifyCmd(), url, "--region", testRegion)
	require.NoError(t, err, out)
	loud(t, "verify", out)

	dest = t.TempDir()
	out, err = runOut(t, NewRestoreCmd(), url, dest, "--all", "--allow-mixed-roots", "--region", testRegion)
	require.NoError(t, err, out)
	loud(t, "restore --allow-mixed-roots", out)
	got, err := os.ReadFile(filepath.Join(dest, "y.txt"))
	require.NoError(t, err, out)
	assert.Equal(t, "cargoship-test 1713 y, v2\n", string(got), "v2's y.txt is at the root")

	// A chain of one root is quiet.
	out, err = runOut(t, NewVerifyCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+v1, "--region", testRegion)
	require.NoError(t, err, out)
	assert.NotContains(t, out, "source roots")
}

// incrementalUpload runs an upload of src to prefix as upload id, to the end,
// with set applied to its pipeline configuration: a version the CLI may not
// make, such as one on a parent from another root.
func (e *uploadEmulator) incrementalUpload(t *testing.T, src, prefix, id string, set func(*pipeline.PipelineConfig)) {
	t.Helper()
	client := s3.NewFromConfig(aws.Config{Region: testRegion, BaseEndpoint: aws.String(substrateURL),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")},
		func(o *s3.Options) { o.UsePathStyle = true })
	cfg := pipeline.DefaultUploadConfig()
	cfg.S3Bucket, cfg.S3Prefix, cfg.S3Region, cfg.S3Client = e.bucket, prefix, testRegion, client
	cfg.S3StorageClass = "STANDARD"
	cfg.UploadID, cfg.SourcePath = id, src
	set(cfg)
	asUploadIncremental(cfg)
	p, err := pipeline.NewPipeline(cfg)
	require.NoError(t, err)
	defer func() { _ = p.Close() }() // #3155 review, round 3: the lock of its upload's runs
	_, err = p.Run(context.Background(), src)
	require.NoError(t, err)
}
