package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	s3pkg "github.com/scttfrdmn/cargoship/pkg/aws/s3"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// retrievalsS3 reports every key as a 1 GiB object, GLACIER with no restore
// or, when accessible, STANDARD, and records the key of each RestoreObject
// call.
type retrievalsS3 struct {
	accessible bool
	requested  []string
}

func (f *retrievalsS3) HeadObject(context.Context, *s3.HeadObjectInput, ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	class := s3types.StorageClassGlacier
	if f.accessible {
		class = s3types.StorageClassStandard
	}
	return &s3.HeadObjectOutput{StorageClass: class, ContentLength: aws.Int64(1 << 30)}, nil
}

func (f *retrievalsS3) RestoreObject(_ context.Context, in *s3.RestoreObjectInput,
	_ ...func(*s3.Options)) (*s3.RestoreObjectOutput, error) {
	f.requested = append(f.requested, aws.ToString(in.Key))
	return &s3.RestoreObjectOutput{}, nil
}

// unwritable2104 is an upload from a Linux source in three chunks: c0 holds
// only CON, c1 holds ok.txt and "d /f.txt", and c2 holds only x?y.txt and
// a\b.txt. Windows can create none of them but ok.txt.
func unwritable2104() (*manifest.SelectiveExtractor, []string) {
	m := &manifest.Manifest{Version: manifest.ManifestVersion, Bucket: "b", SourcePath: "/src",
		Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: "c0.tar.zst"}, {ID: 1, S3Key: "c1.tar.zst"}, {ID: 2, S3Key: "c2.tar.zst"}},
		Files: []manifest.FileEntry{
			{Path: "/src/CON", Size: 1, ChunkID: 0, S3Key: "c0.tar.zst"},
			{Path: "/src/ok.txt", Size: 1, ChunkID: 1, S3Key: "c1.tar.zst"},
			{Path: "/src/d /f.txt", Size: 1, ChunkID: 1, S3Key: "c1.tar.zst"},
			{Path: "/src/x?y.txt", Size: 1, ChunkID: 2, S3Key: "c2.tar.zst"},
			{Path: `/src/a\b.txt`, Size: 1, ChunkID: 2, S3Key: "c2.tar.zst"},
		}}
	se := manifest.NewSelectiveExtractor(m, nil, 0).SetFlatten(false)
	return se, []string{"/src/CON", "/src/ok.txt", "/src/d /f.txt", "/src/x?y.txt", `/src/a\b.txt`}
}

// refusing is an extractor that refuses refused, as Windows' rules refuse
// such names, and resolves chunk keys as its SelectiveExtractor does.
type refusing struct {
	*manifest.SelectiveExtractor
	refused []manifest.RefusedTarget
}

func (r refusing) UnwritableTargets([]string, string) []manifest.RefusedTarget { return r.refused }

// RetrievedTargets is targets but those r refuses, whose chunks aren't
// retrieved, as the extractor's own leaves out those its UnwritableTargets
// refuses (#3185 round 2). Like UnwritableTargets, it stands in for the
// platform's rules, which on Windows refuse four of these names.
func (r refusing) RetrievedTargets(targets []string, _ string) []string {
	gone := make(map[string]bool, len(r.refused))
	for _, ref := range r.refused {
		gone[ref.Target] = true
	}
	var rest []string
	for _, t := range targets {
		if !gone[t] {
			rest = append(rest, t)
		}
	}
	return rest
}

// refusal is the refusal of target, a path the manifest records, that
// refusing gives.
func refusal(target string) manifest.RefusedTarget {
	return manifest.RefusedTarget{Target: target, Path: target, Err: errors.New("refusing to restore " + target + ": the reason")}
}

// preflightOf runs a restore's pre-flight of run against client and, but in
// a dry run, its requests, as restore does. It returns the plan, the keys a
// retrieval was requested for, and what the pre-flight said.
func preflightOf(t *testing.T, client *retrievalsS3, run restoreRun) (*preflight, []string, string) {
	t.Helper()
	ctx := context.Background()
	gr := s3pkg.NewGlacierRestorer(client, 0)
	var out bytes.Buffer
	plan, err := glacierPreflight(ctx, &out, gr, "b", run, s3pkg.RestoreTierStandard, 0)
	require.NoError(t, err)
	if !run.dryRun {
		require.NoError(t, requestGlacierRestores(ctx, gr, "b", plan.report, s3pkg.RestoreTierStandard))
	}
	return plan, client.requested, out.String()
}

// TestGlacierPreflight_NoRetrievalForAFileThatWillFail pins #2104 on every
// platform. A restore fails a file whose name the destination can't create
// before it fetches anything for it (#2072), but a restore from Glacier had
// already requested, and paid for, the retrieval of its chunk. The pre-flight
// restore and browse take now requests no retrieval of a chunk only such
// files need, and one another file needs still. It names them, once each,
// where the restore won't name them all: a dry run, a restore that exits
// without --wait before its retrievals finish, and one that refuses more
// than its error lists. Otherwise a restore that runs now, or waits, fails
// each with its reason itself (#2108 review). The refusals stand for what
// Windows' rules give.
func TestGlacierPreflight_NoRetrievalForAFileThatWillFail(t *testing.T) {
	se, targets := unwritable2104()
	refused := []manifest.RefusedTarget{refusal("/src/CON"), refusal("/src/d /f.txt"), refusal("/src/x?y.txt"),
		refusal(`/src/a\b.txt`)}
	// #2112: each line says why, as an 8.3 alias's refusal isn't a name the
	// destination can't create.
	const named = "file(s) %s, so nothing is requested or fetched for them:\n"

	for _, tc := range []struct {
		name               string
		dryRun, wait       bool
		accessible         bool
		requested, sayWill string
	}{
		{"left waiting on its retrievals", false, false, false, "c1.tar.zst", "will fail"},
		{"a dry run", true, false, false, "", "would fail"},
		{"one that waits", false, true, false, "c1.tar.zst", ""},
		{"one that runs now", false, false, true, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &retrievalsS3{accessible: tc.accessible}
			plan, requested, out := preflightOf(t, client, restoreRun{se: refusing{se, refused}, targets: targets,
				destDir: t.TempDir(), dryRun: tc.dryRun, wait: tc.wait})
			assert.Equal(t, []string{"c1.tar.zst"}, plan.keys, "only the chunk ok.txt needs")
			assert.Equal(t, refused, plan.refused)
			if tc.requested == "" {
				assert.Empty(t, requested)
			} else {
				assert.Equal(t, []string{tc.requested}, requested, "only the chunk ok.txt needs is retrieved")
			}
			if tc.sayWill == "" {
				assert.NotContains(t, out, "refusing", "the restore names them itself")
				return
			}
			assert.Contains(t, out, "4 "+fmt.Sprintf(named, tc.sayWill))
			for _, r := range refused {
				assert.Equal(t, 1, strings.Count(out, r.Err.Error()), "each reason once: %s", out)
			}
		})
	}

	t.Run("every file refused", func(t *testing.T) {
		plan, requested, out := preflightOf(t, &retrievalsS3{}, restoreRun{se: refusing{se, refused[:1]},
			targets: []string{"/src/CON"}, destDir: t.TempDir()})
		assert.Empty(t, plan.keys)
		assert.Empty(t, requested, "nothing is retrieved")
		assert.Empty(t, out, "nothing waits, so the restore runs now and names it")
	})
	// #2108 review round 2: a restore's error lists 5 reasons
	// (outcomeReasons) and counts the rest, so one that runs, or waits and
	// then runs, names the refused files here when there are more, and only
	// then.
	for _, n := range []int{outcomeReasons, outcomeReasons + 1} {
		many := append([]manifest.RefusedTarget(nil), refused...)
		manyTargets := append([]string(nil), targets...)
		for i := len(many); i < n; i++ {
			extra := fmt.Sprintf("/src/extra-%d", i)
			many, manyTargets = append(many, refusal(extra)), append(manyTargets, extra)
		}
		for _, tc := range []struct {
			name             string
			wait, accessible bool
		}{{"one that waits", true, false}, {"one that runs now", false, true}} {
			t.Run(fmt.Sprintf("%s, with %d refused", tc.name, n), func(t *testing.T) {
				plan, _, out := preflightOf(t, &retrievalsS3{accessible: tc.accessible}, restoreRun{
					se: refusing{se, many}, targets: manyTargets, destDir: t.TempDir(), wait: tc.wait})
				assert.Equal(t, []string{"c1.tar.zst"}, plan.keys)
				if n <= outcomeReasons {
					assert.Empty(t, out, "its error names them all")
					return
				}
				assert.Contains(t, out, fmt.Sprintf("%d ", n)+fmt.Sprintf(named, "will fail"))
				for _, r := range many {
					assert.Equal(t, 1, strings.Count(out, r.Err.Error()), "each reason once: %s", out)
				}
			})
		}
	}
	t.Run("nothing refused", func(t *testing.T) {
		// A refusing extractor that refuses nothing, as Linux and macOS
		// refuse none of these names: the real rules refuse four on Windows.
		plan, requested, out := preflightOf(t, &retrievalsS3{}, restoreRun{se: refusing{se, nil}, targets: targets,
			destDir: t.TempDir()})
		assert.Equal(t, []string{"c0.tar.zst", "c1.tar.zst", "c2.tar.zst"}, requested)
		assert.Empty(t, plan.refused)
		assert.Empty(t, out)
	})
}

// TestPrintRefused_ListsTwentyAndCountsTheRest pins the note's list: as a
// dry run lists copies (maxListedCopies), it names the first 20 refused files
// and counts the rest, so a tree of many such names doesn't flood the
// terminal. The count line still gives them all.
func TestPrintRefused_ListsTwentyAndCountsTheRest(t *testing.T) {
	var refused []manifest.RefusedTarget
	for i := range maxListedCopies + 2 {
		refused = append(refused, refusal(fmt.Sprintf("/src/n%02d", i)))
	}
	var out bytes.Buffer
	printRefused(&out, refused, false)
	assert.Contains(t, out.String(), fmt.Sprintf("%d file(s) will fail", maxListedCopies+2))
	assert.Equal(t, maxListedCopies, strings.Count(out.String(), "     refusing to restore "), "%s", out.String())
	assert.Contains(t, out.String(), fmt.Sprintf("refusing to restore /src/n%02d: the reason\n", maxListedCopies-1))
	assert.NotContains(t, out.String(), fmt.Sprintf("/src/n%02d", maxListedCopies))
	assert.True(t, strings.HasSuffix(out.String(), "     and 2 more\n"), "%s", out.String())
}

// TestPreflight_AddTo pins a --json dry run's would_fail (#2108 review, Low
// 3): each file it would fail before fetching anything for it, by the path
// the manifest records, with the reason, and [] when there is none, so a
// script reads why the dry run's chunks and bytes leave them out.
func TestPreflight_AddTo(t *testing.T) {
	out := map[string]any{}
	(&preflight{refused: []manifest.RefusedTarget{{Target: "CON", Path: "/src/CON",
		Err: errors.New(`refusing to restore "/src/CON": the reason`)}}}).addTo(out)
	got, err := json.Marshal(out)
	require.NoError(t, err)
	assert.JSONEq(t, `{"would_fail":[{"path":"/src/CON","reason":"refusing to restore \"/src/CON\": the reason"}],"refused_chunks":[]}`,
		string(got))

	out = map[string]any{}
	(&preflight{}).addTo(out)
	got, err = json.Marshal(out)
	require.NoError(t, err)
	assert.JSONEq(t, `{"would_fail":[],"refused_chunks":[]}`, string(got))

	// #2148: and the archived chunks it wouldn't retrieve, as their reads
	// would be refused.
	out = map[string]any{}
	(&preflight{report: &s3pkg.AccessibilityReport{Refused: []s3pkg.RefusedObject{{Key: "p/uploads/u/c0.tar.zst",
		Asked: "p/uploads/u/c0.tar.zst", Err: errors.New("not trusted")}}}}).addTo(out)
	got, err = json.Marshal(out)
	require.NoError(t, err)
	assert.JSONEq(t, `{"would_fail":[],"refused_chunks":[{"key":"p/uploads/u/c0.tar.zst","reason":"not trusted"}]}`, string(got))
}

// TestGlacierPreflight_WhatThisDestinationCantCreate pins #2104 end to end
// on Windows, through the rules a restore applies there
// (SelectiveExtractor.UnwritableTargets): CON's chunk, and the one x?y.txt
// and a\b.txt need, aren't retrieved, and a restore left waiting on its
// retrievals names each with its reason. Elsewhere every name can be
// created, so every chunk is retrieved.
func TestGlacierPreflight_WhatThisDestinationCantCreate(t *testing.T) {
	se, targets := unwritable2104()
	plan, requested, out := preflightOf(t, &retrievalsS3{}, restoreRun{se: se, targets: targets, destDir: t.TempDir()})
	if runtime.GOOS != "windows" {
		assert.Empty(t, plan.refused)
		assert.Equal(t, []string{"c0.tar.zst", "c1.tar.zst", "c2.tar.zst"}, requested)
		return
	}
	assert.Equal(t, []string{"c1.tar.zst"}, requested, "%s", out)
	assert.Contains(t, out, "4 file(s) will fail")
	for _, want := range []string{`refusing to restore "/src/CON": Windows can't create it: the file name "CON"`,
		`refusing to restore "/src/d /f.txt": Windows can't create it: the directory name "d "`,
		`refusing to restore "/src/x?y.txt": Windows can't create it: the file name "x?y.txt"`,
		`refusing to restore "/src/a\\b.txt": Windows can't create it: the file name "a\\b.txt"`} {
		assert.Contains(t, out, want)
	}
}
