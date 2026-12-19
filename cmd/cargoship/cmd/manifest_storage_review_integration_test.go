//go:build integration

package cmd

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// notFoundAs403 is base answering a HEAD of a missing object with 403, as S3
// answers a reader without s3:ListBucket on the bucket. The emulator answers
// 404.
func notFoundAs403(base *s3.Client) *s3.Client {
	mw := middleware.InitializeMiddlewareFunc("notFoundAs403", func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		out, md, err := next.HandleInitialize(ctx, in)
		if _, head := in.Parameters.(*s3.HeadObjectInput); head && manifest.IsNotFound(err) {
			return out, md, &smithy.GenericAPIError{Code: "Forbidden", Message: "Forbidden"}
		}
		return out, md, err
	})
	return s3.New(base.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(mw, middleware.After)
		})
	})
}

// readThroughGuard reads key through the guard a restore of upload id under
// prefix builds, with client c.
func (e *uploadEmulator) readThroughGuard(t *testing.T, c *s3.Client, prefix, id, key string) (*manifest.ManifestStorageGuard, error) {
	t.Helper()
	ctx := context.Background()
	_, es, err := resolveEffectiveManifest(ctx, c, e.kms, e.bucket, prefix, id, false)
	require.NoError(t, err)
	g := es.readGuard(c, e.kms, e.bucket, prefix, id, false, nil)
	out, err := g.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	if err == nil {
		_, _ = io.Copy(io.Discard, out.Body)
		_ = out.Body.Close()
	}
	return g, err
}

// TestReaders_AMissingObjectDoesNotRefuseTheChain pins two findings of the
// #1634 review. The guard judged each plaintext version by a HEAD of the
// first data object it names. Without s3:ListBucket S3 answers 403 for a
// missing object, not 404, and the guard took that for a failed check and
// refused the whole chain: one lost object blocked every read. And when that
// object was missing (404), the version it would have judged went unjudged,
// so a plaintext HEAD planted over it passed. The guard now looks for up to
// three objects of a version and passes over one it can't see, and a version
// none of whose objects it sees is judged against them as they are read.
func TestReaders_AMissingObjectDoesNotRefuseTheChain(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	k := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test review a\n", "b.txt": "cargoship-test review b\n"})
	const prefix = "missing1634"
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k))
	touchFile(t, src, "c.txt", "cargoship-test review c\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k))
	ms, unreadable, err := listUploadManifestsChecked(context.Background(), e.s3, e.kms, e.bucket, prefix)
	require.NoError(t, err)
	require.Empty(t, unreadable)
	require.Len(t, ms, 2)
	head, v1 := ms[0], ms[1]
	if v1.VersionOrdinal > head.VersionOrdinal {
		head, v1 = v1, head
	}
	require.Len(t, v1.Files, 2)
	at := func(f manifest.FileEntry) string {
		return manifest.ResolveObjectKeyAt(v1.Prefix, prefix, e.bucket, f.S3Key)
	}
	first, second := at(v1.Files[0]), at(v1.Files[1])
	e.deleteKeys(t, first) // the object the guard samples v1 by is lost

	t.Run("S3 answers 403 for it", func(t *testing.T) {
		g, err := e.readThroughGuard(t, notFoundAs403(e.s3), prefix, head.UploadID, second)
		require.NoError(t, err, "one missing object doesn't refuse the chain")
		assert.NoError(t, g.Err())
	})
	t.Run("S3 answers 404 for it", func(t *testing.T) {
		g, err := e.readThroughGuard(t, e.s3, prefix, head.UploadID, second)
		require.NoError(t, err)
		assert.NoError(t, g.Err())
	})
	t.Run("a plaintext HEAD planted over it is refused", func(t *testing.T) {
		e.plantEmptyHead(t, prefix, head.UploadID, emptyHead{deleted: []string{v1.Files[1].Path}})
		for _, c := range []*s3.Client{e.s3, notFoundAs403(e.s3)} {
			g, err := e.readThroughGuard(t, c, prefix, head.UploadID, second)
			require.Error(t, err, "the planted HEAD decides what is read of v1")
			assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
			assert.ErrorIs(t, g.Err(), manifest.ErrManifestDowngrade)
		}
	})
}

// TestReaders_AChainIntoAnotherDatasetNamesTheWayOut pins the #1634 review's
// finding on ErrChainDatasetMismatch: verify, sync and prune refuse a chain
// whose versions record different datasets, and there is no override. The
// refusal now names the version that links into the other dataset and how to
// remove it, and delete removes it, after which sync and prune work again.
func TestReaders_AChainIntoAnotherDatasetNamesTheWayOut(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "mismatch1634"
	other := writeSourceTree(t, map[string]string{"y.txt": "cargoship-test review y\n"})
	require.NoError(t, e.sync(t, other, prefix))
	src := writeSourceTree(t, map[string]string{"x.txt": "cargoship-test review x\n"})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "z.txt", "cargoship-test review z\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 3)
	y, x1, x2 := vs[0], vs[1], vs[2]
	require.Equal(t, x1.UploadID, x2.PreviousManifestID)
	require.NotEqual(t, y.DatasetID, x2.DatasetID)

	// x2 is rewritten to name y, of the other dataset, as its parent.
	x2.PreviousManifestID = y.UploadID
	data, err := x2.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, x2.UploadID, manifest.ManifestFileNameGZ)), Body: bytes.NewReader(data)})
	require.NoError(t, err)

	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + x2.UploadID
	wayOut := func(t *testing.T, err error) {
		t.Helper()
		var me *manifest.ChainDatasetMismatchError
		require.ErrorAs(t, err, &me)
		assert.ErrorIs(t, err, manifest.ErrChainDatasetMismatch)
		assert.Equal(t, x2.UploadID, me.UploadID)
		assert.Equal(t, y.UploadID, me.Parent)
		assert.ErrorContains(t, err, "upload "+x2.UploadID+" names upload "+y.UploadID)
		assert.ErrorContains(t, err, "cargoship delete")
	}
	t.Run("verify", func(t *testing.T) {
		out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion)
		t.Log(out)
		wayOut(t, err)
	})
	t.Run("sync", func(t *testing.T) {
		wayOut(t, e.sync(t, src, prefix))
	})
	t.Run("prune", func(t *testing.T) {
		c := NewDatasetCmd()
		var out bytes.Buffer
		c.SetOut(&out)
		c.SetErr(&out)
		c.SetArgs([]string{"prune", "s3://" + e.bucket + "/" + prefix, "--dataset-id", x2.DatasetID, "--keep-last", "1",
			"--force", "--region", testRegion})
		c.SilenceUsage = true
		wayOut(t, c.Execute())
	})
	t.Run("delete removes it, and sync and prune work again", func(t *testing.T) {
		out, err := runOut(t, NewDeleteCmd(), url, "--yes", "--region", testRegion)
		t.Log(out)
		require.NoError(t, err, out)
		require.Len(t, deletionTestVersions(t, e, prefix), 2)
		touchFile(t, src, "x.txt", "cargoship-test review x, v3\n", time.Now().Add(-time.Minute))
		require.NoError(t, e.sync(t, src, prefix))
		pruneKeepLast(t, e, prefix, x1.DatasetID, 1)
	})
}
