package manifest

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ownVersions2778 is a chain of n versions recorded under x//y, newest
// first, each a direct version with its own file where a direct upload
// before #2052 stored it, under x/y/uploads/<its id>/files/.
func ownVersions2778(n int) []*Manifest {
	chain := make([]*Manifest, n)
	root := fmt.Sprintf("20261222-%016x", 0x2800)
	for i := range n {
		id := fmt.Sprintf("20261222-%016x", 0x2800+i)
		m := ownCleaned2738("x//y", fmt.Sprintf("f%d.txt", i), "x/y/uploads/"+id+"/files/"+fmt.Sprintf("f%d.txt", i))
		m.UploadID, m.DatasetID, m.Version = id, root, ManifestVersion
		if i > 0 {
			m.PreviousManifestID, m.SyncType = fmt.Sprintf("20261222-%016x", 0x2800+i-1), SyncTypeIncremental
		}
		chain[n-1-i] = m
	}
	return chain
}

// fileKeys2778 is the key of each file of chain.
func fileKeys2778(chain []*Manifest) []string {
	var keys []string
	for _, m := range chain {
		for _, f := range m.Files {
			keys = append(keys, f.S3Key)
		}
	}
	return keys
}

// treeCounts is l, counting the listings of each uploads/ tree of the
// datasets stored at x/y (compactedRootTrees), and refusing those of the
// trees in denied, as S3 refuses a role whose s3:ListBucket doesn't cover
// them.
type treeCounts struct {
	*treeLister
	denied []string
	of     map[string]int
}

func (l *treeCounts) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	tree := ""
	for _, t := range compactedRootTrees("x/y") {
		if strings.HasPrefix(aws.ToString(in.Prefix), t) {
			tree = t
		}
	}
	l.of[tree]++
	if slices.Contains(l.denied, tree) {
		return nil, &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied"}
	}
	return l.treeLister.ListObjectsV2(ctx, in, opts...)
}

// total is how many listings l was asked for.
func (l *treeCounts) total() int {
	n := 0
	for _, c := range l.of {
		n += c
	}
	return n
}

// TestMarkCachedView_ListsTheRootsOfAManyVersionViewOnce pins #2778 review
// round 2, 1. A ghostship agent reads its manifest cache's view back each
// cycle, and MarkCachedView judges each version's own files again
// (markOwnCleanedRootsOfView). It walked the uploads/ trees at the cleaned
// prefix once for each version, four LISTs a version, each a walk of every
// root there, so a view of 20 made 80. It lists them once a call, and a
// root that holds a manifest still refuses its version's files.
func TestMarkCachedView_ListsTheRootsOfAManyVersionViewOnce(t *testing.T) {
	chain := ownVersions2778(20)
	held := "x/y/uploads/" + chain[5].UploadID + "/manifest.json.gz"
	l := &treeCounts{treeLister: &treeLister{keys: append(fileKeys2778(chain), held)}, of: map[string]int{}}
	for cycle := range 2 {
		view := readBackView(t, MergeView(chain))
		before := l.total()
		MarkCachedView(context.Background(), l, "b", "x//y", view)
		assert.LessOrEqual(t, l.total()-before, 4, "cycle %d: a walk of each tree, once: %v", cycle, l.of)
		k := NewObjectKeys(view, "x//y")
		for i, m := range chain {
			err := k.CompactedRootErr(k.Key(m.Files[0].S3Key))
			if i == 5 {
				assert.True(t, IsCleanedRootHeld(err), "cycle %d: version %d refused: %v", cycle, i, err)
				continue
			}
			assert.NoError(t, err, "cycle %d: version %d", cycle, i)
		}
	}
}

// TestMarkOwnCleanedRoots_AOneVersionReadListsItsOwnRoot pins #2778 review
// round 2, 2. A read of one version walked every uploads/ tree at the
// cleaned prefix to its end, every root of every upload stored there, to
// judge its own root: a one-version restore against a large x/y dataset
// listed it all. It lists its own root in each tree, four LISTs.
func TestMarkOwnCleanedRoots_AOneVersionReadListsItsOwnRoot(t *testing.T) {
	const files = "x/y/uploads/" + id2738 + "/files/a.txt"
	keys := []string{files}
	for i := range 3000 {
		root := fmt.Sprintf("x/y/uploads/20261101-%016x/", i)
		keys = append(keys, root+"files/a.txt", root+"manifest.json.gz")
	}
	l := &treeCounts{treeLister: &treeLister{keys: keys, page: 100}, of: map[string]int{}}
	m := ownCleaned2738("x//y", "a.txt", files)
	markOwnCleanedRoots(context.Background(), l, nil, "b", "x//y", m)
	assert.Equal(t, 4, l.total(), "its own root, in each tree: %v", l.of)
	k := NewObjectKeys(m, "x//y")
	assert.NoError(t, k.CompactedRootErr(k.Key(files)))
	assert.Equal(t, files, k.Key(files), "read where the upload stored it")
}

// TestMarkOwnCleanedRoots_AManifestStoredSinceIsSeenByTheNextRead pins
// #2778 review round 2, 4, through a real client, whose listing round 1
// kept for the process. A shell session or an agent read a root as holding
// no manifest for as long as it ran, after an upload stored its manifest
// there. Nothing a read lists is kept past it.
func TestMarkOwnCleanedRoots_AManifestStoredSinceIsSeenByTheNextRead(t *testing.T) {
	const files = "x/y/uploads/" + id2738 + "/files/a.txt"
	ctx := context.Background()
	l := &treeLister{keys: []string{files}}
	c := listedOver(t, l)

	first := ownCleaned2738("x//y", "a.txt", files)
	markOwnCleanedRoots(ctx, c, nil, "b", "x//y", first)
	k := NewObjectKeys(first, "x//y")
	require.NoError(t, k.CompactedRootErr(k.Key(files)), "no manifest in the root: read")

	l.keys = append(l.keys, "x/y/uploads/"+id2738+"/manifest.json.gz") // an upload stored there since
	next := ownCleaned2738("x//y", "a.txt", files)
	markOwnCleanedRoots(ctx, c, nil, "b", "x//y", next)
	k = NewObjectKeys(next, "x//y")
	err := k.CompactedRootErr(k.Key(files))
	assert.True(t, IsCleanedRootHeld(err), "refused, naming the manifest: %v", err)
}

// TestResolveChain_ListsTheOwnRootsOfAChainOnce pins #2778 review round 2,
// 5 and 2, for a chain read. Each version a chain read fetches judges its
// own root, and a tree S3 refuses a listing of was listed again for each
// version, as was every other; a chain of 20 made 76 LISTs. A read lists a
// refused tree once, and a chain's roots in a bounded number: each version's
// own root, four LISTs, for the first eight (ownRootThreshold), then each
// tree once.
func TestResolveChain_ListsTheOwnRootsOfAChainOnce(t *testing.T) {
	for _, n := range []int{3, 20} {
		t.Run(fmt.Sprint(n, " versions"), func(t *testing.T) {
			chain := ownVersions2778(n)
			byID := map[string]*Manifest{}
			for _, m := range chain {
				byID[m.UploadID] = m
			}
			l := &treeCounts{treeLister: &treeLister{keys: fileKeys2778(chain)}, denied: []string{"x/y//uploads/"},
				of: map[string]int{}}
			fetch := func(ctx context.Context, id string) (*Manifest, error) {
				m := byID[id]
				markOwnCleanedRoots(ctx, l, nil, "b", "x//y", m)
				return m, nil
			}
			_, err := ResolveChain(context.Background(), chain[0], fetch)
			require.NoError(t, err)
			assert.Equal(t, 1, l.of["x/y//uploads/"], "a refused tree, once: %v", l.of)
			assert.LessOrEqual(t, l.total(), 4*8+4, "bounded: %v", l.of)
			for _, m := range chain[1:] {
				k := NewObjectKeys(m, "x//y")
				assert.NoError(t, k.CompactedRootErr(k.Key(m.Files[0].S3Key)), "read as v0.54.0 read it")
			}
		})
	}
}
