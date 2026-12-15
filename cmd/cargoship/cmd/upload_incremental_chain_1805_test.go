package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// chainOf1805 is a source with older.txt, which only v1 records, and same.txt,
// which v2 records, both as stored under the prefix "p", at keys relative to
// it as an upload records them.
func chainOf1805(t *testing.T) (src string, v1, v2 *manifest.Manifest, fetch manifest.ChainFetcher) {
	t.Helper()
	src = t.TempDir()
	entry := func(name string) manifest.FileEntry {
		t.Helper()
		p := filepath.Join(src, name)
		require.NoError(t, os.WriteFile(p, []byte("cargoship-test 1805 "+name), 0o600))
		fi, err := os.Stat(p)
		require.NoError(t, err)
		return manifest.FileEntry{Path: p, Size: fi.Size(), ModTime: fi.ModTime(), S3Key: "uploads/u-" + name + "/files/" + name}
	}
	v1 = &manifest.Manifest{UploadID: "u-v1", SourcePath: src, Prefix: "p", DatasetID: "u-v1", VersionOrdinal: 1,
		Files: []manifest.FileEntry{entry("older.txt")}}
	v2 = &manifest.Manifest{UploadID: "u-v2", SourcePath: src, Prefix: "p", DatasetID: "u-v1", VersionOrdinal: 2,
		PreviousManifestID: "u-v1", Files: []manifest.FileEntry{entry("same.txt")}}
	fetch = func(ctx context.Context, id string) (*manifest.Manifest, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if id == v1.UploadID {
			return v1, nil
		}
		return nil, os.ErrNotExist
	}
	return src, v1, v2, fetch
}

// TestTrustChainPlan pins #1805 review round 2: a plan that skipped files on
// the word of the versions before --prev-manifest's (older.txt, here) stands
// only once confirm finds those versions as a read needs them. Otherwise the
// plan compares with --prev-manifest's own files and says so, and a cancelled
// context is returned, not taken for a failed check.
func TestTrustChainPlan(t *testing.T) {
	src, _, v2, fetch := chainOf1805(t)
	ctx := context.Background()
	plan, err := planIncrementalFrom(ctx, &bytes.Buffer{}, v2, src, fetch, anyLocation)
	require.NoError(t, err)
	require.Empty(t, plan.files)
	require.Len(t, plan.fromChain, 1)
	assert.Equal(t, filepath.Join(src, "older.txt"), plan.fromChain[0].Path, "same.txt is v2's own")

	t.Run("confirmed", func(t *testing.T) {
		var warn bytes.Buffer
		got, err := trustChainPlan(ctx, &warn, plan, src, fetch, func(context.Context, *incrementalPlan) error { return nil })
		require.NoError(t, err)
		assert.Same(t, plan, got)
		assert.Empty(t, warn.String())
	})
	t.Run("not confirmed", func(t *testing.T) {
		var warn bytes.Buffer
		got, err := trustChainPlan(ctx, &warn, plan, src, fetch, func(context.Context, *incrementalPlan) error {
			return errors.New("cargoship-test 1805: an object is gone")
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"older.txt"}, got.files, "compared with v2's own files")
		assert.Empty(t, got.fromChain)
		assert.Contains(t, warn.String(), "cargoship-test 1805: an object is gone")
		assert.Contains(t, warn.String(), "Comparing with the files upload u-v2 itself records instead")
	})
	t.Run("cancelled", func(t *testing.T) {
		cctx, cancel := context.WithCancel(ctx)
		var warn bytes.Buffer
		_, err := trustChainPlan(cctx, &warn, plan, src, fetch, func(context.Context, *incrementalPlan) error {
			cancel()
			return context.Canceled
		})
		require.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, warn.String(), "a cancelled check is no fallback")
	})
	t.Run("nothing skipped on the chain's word", func(t *testing.T) {
		own := *plan
		own.fromChain = nil
		got, err := trustChainPlan(ctx, &bytes.Buffer{}, &own, src, fetch, func(context.Context, *incrementalPlan) error {
			t.Fatal("confirm runs only for files skipped on the chain's word")
			return nil
		})
		require.NoError(t, err)
		assert.Same(t, &own, got)
	})
}

// TestPlanIncrementalFrom_ACancelledChainReadFails pins #1805 review round 2,
// N3: a chain read the context cancelled fails the plan. It isn't taken for a
// chain that can't be read, which falls back to --prev-manifest's own files.
func TestPlanIncrementalFrom_ACancelledChainReadFails(t *testing.T) {
	src, _, v2, fetch := chainOf1805(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var warn bytes.Buffer
	_, err := planIncrementalFrom(ctx, &warn, v2, src, fetch, anyLocation)
	require.ErrorIs(t, err, context.Canceled)
	assert.ErrorContains(t, err, "read the versions upload u-v2 builds on")
	assert.Empty(t, warn.String(), "no fallback")
}

// listedRoots is an s3ListObjectsAPI holding objects, which records each
// prefix it is asked to list.
type listedRoots struct {
	objects []string
	err     error
	listed  []string
}

func (l *listedRoots) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	l.listed = append(l.listed, aws.ToString(in.Prefix))
	if l.err != nil {
		return nil, l.err
	}
	out := &s3.ListObjectsV2Output{}
	for _, k := range l.objects {
		if strings.HasPrefix(k, aws.ToString(in.Prefix)) {
			out.Contents = append(out.Contents, types.Object{Key: aws.String(k), Size: aws.Int64(1)})
		}
	}
	return out, nil
}

// TestChainSkipsStored pins #1805 review round 2's check of the files a plan
// skipped on the word of the versions before --prev-manifest's: each data
// object is found by a listing. #2298: one listing of the uploads tree the
// roots are in, and one of the legacy tree, in place of one of each root
// and its legacy twin.
func TestChainSkipsStored(t *testing.T) {
	src, _, v2, fetch := chainOf1805(t)
	plan, err := planIncrementalFrom(context.Background(), &bytes.Buffer{}, v2, src, fetch, anyLocation)
	require.NoError(t, err)
	require.Len(t, plan.fromChain, 1)
	key := manifest.NewObjectKeys(plan.effective, "p").Key(plan.fromChain[0].S3Key)

	t.Run("stored", func(t *testing.T) {
		l := &listedRoots{objects: []string{key}}
		require.NoError(t, chainSkipsStored(context.Background(), l, "b", "p", plan))
		assert.ElementsMatch(t, []string{"p/uploads/", "p//uploads/"}, l.listed)
		seen := map[string]bool{}
		for _, p := range l.listed {
			assert.False(t, seen[p], "%s is listed once", p)
			seen[p] = true
		}
	})
	t.Run("gone", func(t *testing.T) {
		err := chainSkipsStored(context.Background(), &listedRoots{}, "b", "p", plan)
		require.Error(t, err)
		assert.ErrorContains(t, err, "s3://b/"+key+", the data object of "+plan.fromChain[0].Path+", isn't stored")
	})
	t.Run("not listed", func(t *testing.T) {
		err := chainSkipsStored(context.Background(), &listedRoots{err: errors.New("cargoship-test 1805: SlowDown")}, "b", "p", plan)
		assert.ErrorContains(t, err, "cargoship-test 1805: SlowDown")
	})
}
