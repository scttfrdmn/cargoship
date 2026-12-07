package cmd

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestChainFallbackWarning_NamesAtMostFiveLostPaths pins #1818 review round
// 4's N2: the warning quotes the first maxNamedLostPaths (5) paths no stored
// copy of remains, in the plan's order, and counts the rest.
func TestChainFallbackWarning_NamesAtMostFiveLostPaths(t *testing.T) {
	root := t.TempDir()
	linkAt := func(i int) string { return filepath.Join(root, fmt.Sprintf("link-%d.txt", i)) }
	// links returns a plan that kept n links out, each a path v1 records, and
	// the error of a check that found none of v1's copies stored.
	links := func(n int) (*incrementalPlan, error) {
		plan := &incrementalPlan{prevUploadID: "u-v2", effective: &manifest.Manifest{UploadID: "u-v2"}}
		missing := &chainObjectsMissingError{bucket: "b"}
		for i := range n {
			prev := manifest.FileEntry{Path: linkAt(i), S3Key: fmt.Sprintf("uploads/u-v1/files/link-%d.txt", i)}
			plan.fromChain = append(plan.fromChain, prev)
			plan.fromChainNotRegular = append(plan.fromChainNotRegular,
				pipeline.NotRegularEntry{Path: linkAt(i), Tracked: true, Previous: prev})
			missing.keys = append(missing.keys, "p/"+prev.S3Key)
			missing.files = append(missing.files, prev.Path)
		}
		return plan, missing
	}
	quoted := func(from, to int) string {
		var q []string
		for i := from; i < to; i++ {
			q = append(q, strconv.Quote(linkAt(i)))
		}
		return strings.Join(q, ", ")
	}
	const lead = "path(s) are no longer regular files and can't be uploaded again; the copy a version before upload " +
		"u-v2 recorded for each isn't stored, so no stored copy of them remains: "
	for _, tc := range []struct {
		n          int
		want, rest string
	}{
		{1, quoted(0, 1) + "\n", ""},
		{5, quoted(0, 5) + "\n", ""},
		{6, quoted(0, 5) + ", and 1 more\n", quoted(5, 6)},
		{7, quoted(0, 5) + ", and 2 more\n", quoted(5, 6)},
	} {
		t.Run(fmt.Sprint(tc.n), func(t *testing.T) {
			got := chainFallbackWarning(links(tc.n))
			assert.Contains(t, got, fmt.Sprintf("%d %s%s", tc.n, lead, tc.want))
			if tc.rest != "" {
				assert.NotContains(t, got, tc.rest, "past the first five, the paths are counted")
			}
		})
	}
}

// TestIncrementalParent_AnUnchangedRunsWarning pins #1818 review round 4: an
// upload with no changes checks the version it builds on for data objects a
// delete removed, and records no version. So a role that can't list that
// version is told the check doesn't run, not that one before "this version is
// recorded" doesn't.
func TestIncrementalParent_AnUnchangedRunsWarning(t *testing.T) {
	var warn bytes.Buffer
	p, err := incrementalParent(context.Background(), &warn, deniedS3("AccessDenied"), "b", "p", "u1",
		parentRole{unchanged: true})
	require.NoError(t, err)
	assert.Nil(t, p)
	assert.Contains(t, warn.String(), "the version this upload builds on (upload u1, --prev-manifest) can't be listed (")
	assert.Contains(t, warn.String(), "), so it isn't checked for data objects a `cargoship delete` removed\n")
	assert.NotContains(t, warn.String(), "before this version is recorded")
}
