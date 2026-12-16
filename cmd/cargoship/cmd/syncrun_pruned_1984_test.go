package cmd

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// keyLister answers a listing from keys, as S3 does, in key order: with a
// "/" delimiter, the keys directly under the prefix, and the prefixes one
// "/" below it; without one, the keys under the prefix after StartAfter, or
// after the continuation token, page keys a page (1,000 when 0, #2378).
// lists counts the listings, and fail, when set, fails the listing of a
// prefix it holds. A delimited listing is one page.
type keyLister struct {
	keys  []string
	fail  map[string]error
	lists *atomic.Int32
	page  int
}

func (l keyLister) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	if l.lists != nil {
		l.lists.Add(1)
	}
	prefix := aws.ToString(in.Prefix)
	if err := l.fail[prefix]; err != nil {
		return nil, err
	}
	after := aws.ToString(in.StartAfter)
	if t := aws.ToString(in.ContinuationToken); t != "" {
		after = t
	}
	limit := l.page
	if limit == 0 {
		limit = 1000
	}
	keys := slices.Clone(l.keys)
	slices.Sort(keys)
	out := &s3.ListObjectsV2Output{}
	seen := map[string]bool{}
	for _, k := range keys {
		rest, under := strings.CutPrefix(k, prefix)
		if !under || k <= after {
			continue
		}
		if i := strings.Index(rest, "/"); aws.ToString(in.Delimiter) == "/" && i >= 0 {
			if p := prefix + rest[:i+1]; !seen[p] {
				seen[p] = true
				out.CommonPrefixes = append(out.CommonPrefixes, types.CommonPrefix{Prefix: aws.String(p)})
			}
			continue
		}
		if in.Delimiter == nil && len(out.Contents) == limit {
			out.IsTruncated = aws.Bool(true)
			out.NextContinuationToken = out.Contents[len(out.Contents)-1].Key
			break
		}
		out.Contents = append(out.Contents, types.Object{Key: aws.String(k)})
	}
	return out, nil
}

// TestPrunedVersions pins which versions #1984 records pruned: those with an
// object under one of their roots, current or pre-#1012, and no final
// manifest under either. A version's chunks are under a shard prefix, which
// a "/"-delimited listing names without listing them.
func TestPrunedVersions(t *testing.T) {
	const (
		pruned   = "20261207-0000000000000001"
		kept     = "20261207-0000000000000002"
		gone     = "20261207-0000000000000003"
		legacy   = "20261207-0000000000000004"
		backedUp = "20261207-0000000000000005"
		direct   = "20261207-0000000000000006"
	)
	cur := func(id, name string) string { return manifest.UploadsPrefixes("p")[0] + id + "/" + name }
	old := func(id, name string) string { return manifest.UploadsPrefixes("p")[1] + id + "/" + name }
	keys := []string{
		cur(pruned, "shard-1/chunk-1.tar.zst"),
		cur(kept, manifest.ManifestFileNameGZ), cur(kept, "shard-1/chunk-1.tar.zst"),
		old(legacy, manifest.ManifestFileNameGZ), cur(legacy, "shard-1/chunk-1.tar.zst"),
		cur(backedUp, manifest.ManifestFileNameGZ+preCompactBackupSuffix), cur(backedUp, "shard-2/chunk-2.tar.zst"),
		cur(direct, "files/a.txt"),
	}
	var lists atomic.Int32
	got, err := prunedVersions(context.Background(), keyLister{keys: keys, lists: &lists}, "b", "p",
		[]string{pruned, kept, gone, legacy, backedUp, direct})
	require.NoError(t, err)
	assert.Equal(t, []string{pruned, backedUp, direct}, got,
		"a manifest under either root keeps a version, a backup isn't one, and a root with nothing is a delete's")
	assert.Equal(t, int32(4), lists.Load(), "#2378: one listing of the uploads tree, one of the pre-#1012 tree for "+
		"the versions with no manifest at their current root, and two of gone, which neither listing found an object "+
		"of, root by root, as each version's were (#2030 review L1)")

	t.Run("a failed listing is the cycle's", func(t *testing.T) {
		boom := errors.New("cargoship-test 1984 listing failed")
		for _, at := range []string{manifest.UploadsPrefixes("p")[0], manifest.UploadsPrefixes("p")[1] + gone + "/"} {
			l := keyLister{keys: keys, fail: map[string]error{at: boom}}
			_, err := prunedVersions(context.Background(), l, "b", "p", []string{gone, kept})
			require.ErrorIs(t, err, boom, at)
		}
	})
	t.Run("none asked, none listed", func(t *testing.T) {
		var n atomic.Int32
		got, err := prunedVersions(context.Background(), keyLister{keys: keys, lists: &n}, "b", "p", nil)
		require.NoError(t, err)
		assert.Empty(t, got)
		assert.Zero(t, n.Load())
	})
	t.Run("in the order asked", func(t *testing.T) {
		got, err := prunedVersions(context.Background(), keyLister{keys: keys}, "b", "p", []string{direct, pruned})
		require.NoError(t, err)
		assert.True(t, slices.Equal([]string{direct, pruned}, got), "%v", got)
	})
}

// TestEmptiedWarning_OfOneAndOfTwo pins the heartbeat's note of versions
// judged emptied by a balance for one version and for two: "If they were
// deleted", not "If them was deleted". p has a manifest cache, as a cycle
// that judges a version emptied does: it is on its cache (#2027).
func TestEmptiedWarning_OfOneAndOfTwo(t *testing.T) {
	cache, err := manifestcache.NewStore(t.TempDir())
	require.NoError(t, err)
	p := syncRunParams{bucket: "b", prefix: "p", sourcePath: "/src", writerID: "w1", manifestCache: cache}
	one := emptiedWarning(p, []string{"v1"}, "p/uploads/v2/shard-1/chunk-rebalance-1.tar.zst")
	assert.Contains(t, one, "So this cycle takes it for emptied")
	assert.Contains(t, one, "If it was deleted, the dataset as cached doesn't restore")
	two := emptiedWarning(p, []string{"v1", "v2"}, "p/uploads/v3/shard-1/chunk-rebalance-1.tar.zst")
	assert.Contains(t, two, "So this cycle takes them for emptied")
	assert.Contains(t, two, "If they were deleted, the dataset as cached doesn't restore")
	for _, w := range []string{one, two} {
		assert.Contains(t, w, shellarg.RemoveCommand(agentPath(cache.EntryPath(cacheKeyFor(p)))),
			"#2027: the way is removing the entry")
		assert.NotContains(t, w, composeExec+" cargoship sync")
	}
}
