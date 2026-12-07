//go:build unix

package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestTrustChainPlan_ALinkOnTheChainsCopy pins #1818 review round 3 with
// #1805. v1 records older.txt and link.txt, v2 only same.txt, and link.txt is
// now a link. The link's copy is v1's, so it is checked with the files skipped
// on v1's word (fromChain); before, only those were. The warning counts the
// two apart. It names a path that is no longer a regular file only when its
// copy is the one not stored, since such a path can't be uploaded again.
func TestTrustChainPlan_ALinkOnTheChainsCopy(t *testing.T) {
	src, v1, v2, fetch := chainOf1805(t)
	link := filepath.Join(src, "link.txt")
	require.NoError(t, os.WriteFile(link, []byte("cargoship-test 1818 link"), 0o600))
	fi, err := os.Stat(link)
	require.NoError(t, err)
	v1.Files = append(v1.Files, manifest.FileEntry{Path: link, Size: fi.Size(), ModTime: fi.ModTime(),
		S3Key: "uploads/u-link.txt/files/link.txt"})
	outside := filepath.Join(t.TempDir(), "outside.txt")
	require.NoError(t, os.WriteFile(outside, []byte("cargoship-test 1818 link"), 0o600))
	require.NoError(t, os.Remove(link))
	require.NoError(t, os.Symlink(outside, link))

	ctx := context.Background()
	plan, err := planIncrementalFrom(ctx, &bytes.Buffer{}, v2, src, fetch, anyLocation)
	require.NoError(t, err)
	require.Empty(t, plan.files)
	var fromChain []string
	for _, f := range plan.fromChain {
		fromChain = append(fromChain, filepath.Base(f.Path))
	}
	require.ElementsMatch(t, []string{"older.txt", "link.txt"}, fromChain, "the link's copy is v1's, as older.txt's is")
	keys := manifest.NewObjectKeys(plan.effective, "p")
	olderKey, linkKey := keys.Key(v1.Files[0].S3Key), keys.Key(v1.Files[1].S3Key)
	const lost = "1 path(s) are no longer regular files and can't be uploaded again; the copy a version before " +
		"upload u-v2 recorded for each isn't stored, so no stored copy of them remains: "

	for _, tc := range []struct {
		name    string
		confirm func(context.Context, *incrementalPlan) error
		want    []string
		notWant []string
	}{
		// Round 4, N3: the lead counts and names regular files only, and
		// leaves the link to the clause that names it. It counted the link's
		// object as one more file's.
		{"both objects gone", func(ctx context.Context, p *incrementalPlan) error {
			return chainSkipsStored(ctx, &listedRoots{}, "b", "p", p)
		}, []string{"1 file(s) are unchanged since a version before upload u-v2, and s3://b/" + olderKey +
			", the data object of " + filepath.Join(src, "older.txt") + ", isn't stored",
			"so they are uploaded again. " + lost + strconv.Quote(link)}, []string{"more file(s)", "s3://b/" + linkKey}},
		// Round 4, N3: the regular file's object is stored, so the lead
		// doesn't blame it with the link's object.
		{"the link's object gone", func(ctx context.Context, p *incrementalPlan) error {
			return chainSkipsStored(ctx, &listedRoots{objects: []string{olderKey}}, "b", "p", p)
		}, []string{"1 file(s) are unchanged since a version before upload u-v2, and their data objects are stored, but " +
			"a copy the chain records of a path kept out for not being a regular file isn't. Comparing with the files " +
			"upload u-v2 itself records instead, so they are uploaded again. " + lost + strconv.Quote(link)},
			[]string{"more file(s)", "s3://b/" + linkKey}},
		{"only the regular file's object gone", func(ctx context.Context, p *incrementalPlan) error {
			return chainSkipsStored(ctx, &listedRoots{objects: []string{linkKey}}, "b", "p", p)
		}, []string{"1 file(s) are unchanged since a version before upload u-v2", "s3://b/" + olderKey,
			"so they are uploaded again\n"}, []string{"no longer regular files"}},
		{"the chain refused", func(context.Context, *incrementalPlan) error {
			return errors.New("cargoship-test 1818: the chain is refused")
		}, []string{"1 file(s) are unchanged since a version before upload u-v2, and cargoship-test 1818: the chain is refused"},
			[]string{"no longer regular files"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var warn bytes.Buffer
			got, err := trustChainPlan(ctx, &warn, plan, src, fetch, tc.confirm)
			require.NoError(t, err)
			assert.Equal(t, []string{"older.txt"}, got.files, "compared with v2's own files")
			assert.Contains(t, warn.String(), "Comparing with the files upload u-v2 itself records instead")
			for _, s := range tc.want {
				assert.Contains(t, warn.String(), s)
			}
			for _, s := range tc.notWant {
				assert.NotContains(t, warn.String(), s)
			}
		})
	}
}

// TestTrustChainPlan_ANewLinkInAChainedPlan pins #1818 review round 4's N1:
// only a link at a path the chain records has a copy to check (the
// e.Tracked guard in planWith). A new one has none, so a plan whose prev has
// a parent must not check it with the files skipped on the chain's word.
// Checked, its empty entry names no data object, the check fails, and the
// plan compares with prev's own files, so it uploads every file the chain
// holds again.
func TestTrustChainPlan_ANewLinkInAChainedPlan(t *testing.T) {
	src, v1, v2, fetch := chainOf1805(t)
	outside := filepath.Join(t.TempDir(), "outside.txt")
	require.NoError(t, os.WriteFile(outside, []byte("cargoship-test 1818 r4 new link"), 0o600))
	require.NoError(t, os.Symlink(outside, filepath.Join(src, "new-link.txt")))

	ctx := context.Background()
	plan, err := planIncrementalFrom(ctx, &bytes.Buffer{}, v2, src, fetch, anyLocation)
	require.NoError(t, err)
	require.Empty(t, plan.files)
	require.Len(t, plan.notRegular, 1, "the new link is kept out")
	require.False(t, plan.notRegular[0].Tracked)
	require.Len(t, plan.fromChain, 1, "only older.txt is skipped on v1's word")
	assert.Equal(t, filepath.Join(src, "older.txt"), plan.fromChain[0].Path)
	assert.Empty(t, plan.fromChainNotRegular, "a new link has no copy on the chain")

	olderKey := manifest.NewObjectKeys(plan.effective, "p").Key(v1.Files[0].S3Key)
	var warn bytes.Buffer
	got, err := trustChainPlan(ctx, &warn, plan, src, fetch, func(ctx context.Context, p *incrementalPlan) error {
		return chainSkipsStored(ctx, &listedRoots{objects: []string{olderKey}}, "b", "p", p)
	})
	require.NoError(t, err)
	assert.Same(t, plan, got, "v1's object of older.txt is stored, so the plan stands")
	assert.Empty(t, warn.String())
}

// TestTrustChainPlan_ALinkOnPrevsOwnCopy pins the other half of planWith's
// guard (#1889 item 1): a link at a path prev itself records stands on prev's
// copy, which #1746's check of prev's own data objects covers. It isn't
// checked with the files skipped on the chain's word. Checked, it costs a
// check of the chain, and with the copy's object not listed the plan falls
// back with a false warning that a version before prev records it.
func TestTrustChainPlan_ALinkOnPrevsOwnCopy(t *testing.T) {
	src, v1, v2, fetch := chainOf1805(t)
	same := filepath.Join(src, "same.txt")
	outside := filepath.Join(t.TempDir(), "outside.txt")
	require.NoError(t, os.WriteFile(outside, []byte("cargoship-test 1889 own link"), 0o600))
	require.NoError(t, os.Remove(same))
	require.NoError(t, os.Symlink(outside, same))

	ctx := context.Background()
	plan, err := planIncrementalFrom(ctx, &bytes.Buffer{}, v2, src, fetch, anyLocation)
	require.NoError(t, err)
	require.Empty(t, plan.files)
	require.Len(t, plan.notRegular, 1, "same.txt is kept out")
	require.True(t, plan.notRegular[0].Tracked)
	assert.Empty(t, plan.fromChainNotRegular, "same.txt's copy is v2's own")
	assert.Len(t, plan.fromChain, 1, "only older.txt is skipped on v1's word")
	assert.Equal(t, filepath.Join(src, "older.txt"), plan.fromChain[0].Path)

	olderKey := manifest.NewObjectKeys(plan.effective, "p").Key(v1.Files[0].S3Key)
	var warn bytes.Buffer
	got, err := trustChainPlan(ctx, &warn, plan, src, fetch, func(ctx context.Context, p *incrementalPlan) error {
		return chainSkipsStored(ctx, &listedRoots{objects: []string{olderKey}}, "b", "p", p)
	})
	require.NoError(t, err)
	assert.Same(t, plan, got, "v1's object of older.txt is stored, so the plan stands")
	assert.Empty(t, warn.String())
}
