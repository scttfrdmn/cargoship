package cmd

import (
	"bytes"
	"context"
	"fmt"
	"os"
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

// TestChainObjectsMissingError_CountsTheRest pins #1889 item 2: the error names
// the first object that isn't stored and counts the files whose objects
// aren't stored after it, so a warning that quotes it doesn't take one missing
// object for the lot.
func TestChainObjectsMissingError_CountsTheRest(t *testing.T) {
	const first = "s3://b/p/k0, the data object of /src/f0, isn't stored, as a `cargoship delete` interrupted " +
		"before it removed the manifest leaves it"
	for _, tc := range []struct {
		n    int
		want string
	}{
		{1, first},
		{2, first + ", and neither are the data objects of 1 more file(s)"},
		{3, first + ", and neither are the data objects of 2 more file(s)"},
	} {
		t.Run(fmt.Sprint(tc.n), func(t *testing.T) {
			e := &chainObjectsMissingError{bucket: "b"}
			for i := range tc.n {
				e.keys = append(e.keys, fmt.Sprintf("p/k%d", i))
				e.files = append(e.files, fmt.Sprintf("/src/f%d", i))
			}
			assert.Equal(t, tc.want, e.Error())
		})
	}
}

// TestNoteNotRegular_NamesAtMostTwentyEntries pins #1889 item 2: the note names
// the first manifest.MaxNamedSkipped (20) entries an incremental plan kept out
// for not being regular files, one line each, as the scan names those it
// skips; past them it counts them all on one line. Every entry is counted in
// the result.
func TestNoteNotRegular_NamesAtMostTwentyEntries(t *testing.T) {
	const summary = " entries in all are not regular files (symbolic links, FIFOs, sockets or devices): none is " +
		"stored, and where the previous version has a file, its copy stands\n"
	entries := func(n int) []pipeline.NotRegularEntry {
		var es []pipeline.NotRegularEntry
		for i := range n {
			mode := os.ModeSymlink
			if i%2 == 1 {
				mode = os.ModeNamedPipe
			}
			es = append(es, pipeline.NotRegularEntry{Path: fmt.Sprintf("/src/e-%02d", i), Mode: mode})
		}
		return es
	}
	for _, tc := range []struct {
		n, named int
		summary  bool
	}{
		{1, 1, false},
		{manifest.MaxNamedSkipped, manifest.MaxNamedSkipped, false},
		{manifest.MaxNamedSkipped + 1, manifest.MaxNamedSkipped, true},
		{manifest.MaxNamedSkipped + 5, manifest.MaxNamedSkipped, true},
	} {
		t.Run(fmt.Sprint(tc.n), func(t *testing.T) {
			var w bytes.Buffer
			got := noteNotRegular(&w, entries(tc.n))
			assert.EqualValues(t, (tc.n+1)/2, got.Symlinks)
			assert.EqualValues(t, tc.n/2, got.Special)
			out := w.String()
			assert.Equal(t, tc.named, strings.Count(out, "⚠️  Skipping "), "one line for each of the first named")
			assert.Contains(t, out, strconv.Quote(fmt.Sprintf("/src/e-%02d", tc.named-1)))
			assert.NotContains(t, out, strconv.Quote(fmt.Sprintf("/src/e-%02d", tc.named)))
			if tc.summary {
				assert.Contains(t, out, fmt.Sprintf("⚠️  %d%s", tc.n, summary))
				assert.Equal(t, tc.named+1, strings.Count(out, "\n"))
			} else {
				assert.NotContains(t, out, "entries in all")
				assert.Equal(t, tc.named, strings.Count(out, "\n"))
			}
		})
	}
}
