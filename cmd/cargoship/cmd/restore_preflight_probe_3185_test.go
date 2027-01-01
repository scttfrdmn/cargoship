package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	s3pkg "github.com/scttfrdmn/cargoship/pkg/aws/s3"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestGlacierPreflight_ARefusalLeavesNoProbeThere_3185 pins the probes a
// restore that isn't a dry run asks of its destination before its pre-flight
// (#3185), so that the pre-flight selects the files the restore writes by
// the answers the restore selects them by. Each probe removes what it made
// there: a pre-flight that refuses the restore, here by --max-restore-cost,
// with a file it refuses, leaves the destination as it was, as does its dry
// run, which asks none.
func TestGlacierPreflight_ARefusalLeavesNoProbeThere_3185(t *testing.T) {
	const chunk = "uploads/u1/shard-0/chunk-0.tar.zst"
	m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "u1", Bucket: "b", SourcePath: "/src",
		CompressionType: "zstd", Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: chunk}},
		Files: []manifest.FileEntry{
			{Path: "/src/Readme.md", Size: 1 << 20, S3Key: chunk, ChunkID: 0},
			{Path: "/src/gone.txt", Size: 1}, // no object (#3163): the pre-flight refuses it
		}}
	targets := []string{"/src/Readme.md", "/src/gone.txt"}
	for _, dryRun := range []bool{false, true} {
		dest := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dest, "kept.txt"), []byte("cargoship-test 3185"), 0o600))
		before, err := os.ReadDir(dest)
		require.NoError(t, err)
		gr := s3pkg.NewGlacierRestorer(&frozenS3{}, 0)
		run := restoreRun{se: manifest.NewSelectiveExtractor(m, nil, 0).SetNewestNameWins(true), targets: targets,
			destDir: dest, dryRun: dryRun}
		_, err = glacierPreflight(context.Background(), io.Discard, gr, "b", run, s3pkg.RestoreTierStandard, 0.000001)
		require.ErrorContains(t, err, "exceeds --max-restore-cost", "dry run %v", dryRun)
		after, err := os.ReadDir(dest)
		require.NoError(t, err)
		assert.Equal(t, names3185(before), names3185(after), "dry run %v: the probes left nothing there", dryRun)
	}
}

// names3185 is the names of entries.
func names3185(entries []os.DirEntry) []string {
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name()
	}
	return names
}

// caseRename3185 is the merged view of two versions, as the pre-flight
// sees it: v1 stored Readme.md in chunk k1, and v2, after a case-only
// rename, README.md in k2. On a destination that ignores case, the newer
// name supersedes the older under --newest-name-wins (#1043).
func caseRename3185() *manifest.Manifest {
	v1 := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "v1", Bucket: "b", CompressionType: "zstd",
		SourcePath: "/src", Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: k1Of3185}},
		Files: []manifest.FileEntry{{Path: "/src/Readme.md", Size: 128, S3Key: k1Of3185}}}
	v2 := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "v2", PreviousManifestID: "v1", Bucket: "b",
		CompressionType: "zstd", SourcePath: "/src", Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: k2Of3185}},
		Files: []manifest.FileEntry{{Path: "/src/README.md", Size: 128, S3Key: k2Of3185}}}
	return manifest.MergeChain([]*manifest.Manifest{v2, v1})
}

const (
	older3185, newer3185 = "/src/Readme.md", "/src/README.md"
	k1Of3185, k2Of3185   = "uploads/v1/shard-0/chunk-0.tar.zst", "uploads/v2/shard-0/chunk-0.tar.zst"
)

// standardS3 is an S3 whose every object is in STANDARD, readable at once.
type standardS3 struct{}

func (standardS3) HeadObject(context.Context, *s3.HeadObjectInput, ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	return &s3.HeadObjectOutput{StorageClass: s3types.StorageClassStandard, ContentLength: aws.Int64(128)}, nil
}

func (standardS3) RestoreObject(context.Context, *s3.RestoreObjectInput, ...func(*s3.Options)) (*s3.RestoreObjectOutput, error) {
	return nil, errors.New("standardS3: nothing to restore")
}

// caseProbes3185 are the probe answers of the cmd tests of round 2 of
// #3185: one that finds the destination ignores case, and one that fails,
// assuming it does, as the case probe does on macOS and Windows.
var caseProbes3185 = []struct {
	name   string
	answer func() (bool, error)
	failed bool
}{
	{name: "a probe that finds case ignored", answer: func() (bool, error) { return true, nil }},
	{name: "a probe that fails, assuming case ignored", failed: true,
		answer: func() (bool, error) { return true, errors.New("case probe: read-only file system") }},
}

// probedExtractor3185 is an extractor of caseRename3185 under
// --newest-name-wins and --skip-existing whose case probe gives answer,
// with how many times it was asked.
func probedExtractor3185(answer func() (bool, error)) (*manifest.SelectiveExtractor, *int) {
	asked := 0
	se := manifest.NewSelectiveExtractor(caseRename3185(), nil, 0).SetNewestNameWins(true).
		SetExisting(manifest.ExistingSkip).SetDestinationProbes(
		func(*os.Root) (bool, error) { asked++; return answer() },
		func(*os.Root) (bool, error) { return false, nil })
	return se, &asked
}

// TestGlacierPreflight_RetrievesByNoProbe_3185 pins round 2 of #3185 for
// restore's and browse's pre-flight. What it refuses and keeps is decided by
// the answers of the probe it asks of the destination (restoreRun.probe),
// which the restore then writes by. Deleting that call fails this test: the
// probe isn't asked, and the older name, superseded by that answer, is
// kept. An answer a failed probe assumed is no answer: the older name is
// judged by every answer, as a dry run judges it, and kept.
//
// The chunks it retrieves, counts and prices depend on no answer: they are
// the dry run's, whatever the probe answers, so a write in any process
// reads none that wasn't retrieved. They were those of the files the probe's
// answers had it refuse or keep: with a file at the older name's path,
// the older name's chunk was retrieved where the probe said the destination
// ignores case, and not in the dry run. With nothing there, the older
// name's chunk is retrieved.
func TestGlacierPreflight_RetrievesByNoProbe_3185(t *testing.T) {
	targets := []string{older3185, newer3185}
	for _, probe := range caseProbes3185 {
		for _, there := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, a file at the older name's path %v", probe.name, there), func(t *testing.T) {
				dest := t.TempDir()
				if there {
					require.NoError(t, os.WriteFile(filepath.Join(dest, "Readme.md"), []byte("cargoship-test 3185"), 0o600))
				}
				gr := s3pkg.NewGlacierRestorer(standardS3{}, 0)
				se, asked := probedExtractor3185(probe.answer)
				plan, err := glacierPreflight(context.Background(), io.Discard, gr, "b",
					restoreRun{se: se, targets: targets, destDir: dest}, s3pkg.RestoreTierStandard, 0)
				require.NoError(t, err)
				assert.Equal(t, 1, *asked, "the pre-flight asks the destination's probes once")
				for _, r := range plan.refused {
					assert.NotEqual(t, older3185, r.Target, "%v", r.Err)
				}
				assert.Equal(t, there && probe.failed, slices.Contains(plan.kept, older3185),
					"the older name is kept only where a probe didn't say the destination ignores case")

				dry, dryAsked := probedExtractor3185(probe.answer)
				dryPlan, err := glacierPreflight(context.Background(), io.Discard, gr, "b",
					restoreRun{se: dry, targets: targets, destDir: dest, dryRun: true}, s3pkg.RestoreTierStandard, 0)
				require.NoError(t, err)
				require.Zero(t, *dryAsked, "a dry run asks no probe")
				assert.ElementsMatch(t, dryPlan.keys, plan.keys, "the chunks retrieved are the dry run's")
				if !there {
					assert.Contains(t, plan.keys, k1Of3185, "the older name's chunk is retrieved")
				}
			})
		}
	}
}

// TestDownloadReads_ProbesTheDestination_3185 pins round 2 of #3185 for
// `restore jobs download`, which writes in a process of its own: it probes
// the destination again (downloadReads), and keeps under --skip-existing
// what BatchRestore, deciding by the same answer, keeps. Deleting its
// ProbeDestination call fails this test: the probe isn't asked, and the
// older name is kept. An answer a failed probe assumed is no answer: the
// older name, there, is kept, as the write keeps it on a destination that
// keeps case, and its chunk isn't read. Where the probe answered, the older
// name is superseded, and its chunk is judged among those read.
func TestDownloadReads_ProbesTheDestination_3185(t *testing.T) {
	targets := []string{older3185, newer3185}
	for _, probe := range caseProbes3185 {
		t.Run(probe.name, func(t *testing.T) {
			dest := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dest, "Readme.md"), []byte("cargoship-test 3185"), 0o600))
			se, asked := probedExtractor3185(probe.answer)
			skipped, keys := downloadReads(se, targets, dest, nil)
			assert.Equal(t, 1, *asked, "the download asks the destination's probes")
			assert.Equal(t, probe.failed, slices.Contains(skipped, older3185))
			assert.Equal(t, !probe.failed, slices.Contains(keys, k1Of3185))
		})
	}
}
