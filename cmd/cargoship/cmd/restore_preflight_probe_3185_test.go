package cmd

import (
	"bytes"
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
	"github.com/scttfrdmn/cargoship/pkg/restore"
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
// keeps case. Where the probe answered, the older name is superseded.
//
// Round 3: either way, its chunk isn't among the keys the download judges,
// nor the name among the files it reads. The restore didn't retrieve that
// chunk: a dry run, which no answer decides, keeps the older name there.
// Round 2's download judged it where the probe answered. Round 4: none of
// that depends on the volume, as Readme.md is there by that name on any;
// what the download does with the newer name does, so the test asks the
// volume, by README.md, as the download test does.
func TestDownloadReads_ProbesTheDestination_3185(t *testing.T) {
	targets := []string{older3185, newer3185}
	for _, probe := range caseProbes3185 {
		t.Run(probe.name, func(t *testing.T) {
			dest := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dest, "Readme.md"), []byte("cargoship-test 3185"), 0o600))
			se, asked := probedExtractor3185(probe.answer)
			skipped, keys, reads := downloadReads(se, targets, dest, nil)
			assert.Equal(t, 1, *asked, "the download asks the destination's probes")
			assert.Equal(t, probe.failed, slices.Contains(skipped, older3185))
			assert.NotContains(t, keys, k1Of3185, "the restore didn't retrieve the older name's chunk")
			assert.NotContains(t, reads, older3185, "nor does the download read it")
			if _, err := os.Stat(filepath.Join(dest, "README.md")); err == nil {
				// A volume that folds case, as macOS's and Windows' do:
				// Readme.md is README.md too, so the newer name is kept.
				assert.Contains(t, skipped, newer3185)
				assert.NotContains(t, reads, newer3185)
			} else {
				assert.NotContains(t, skipped, newer3185, "a volume that tells case apart, as Linux's does")
				assert.Contains(t, reads, newer3185, "the newer name is written")
				assert.Contains(t, keys, k2Of3185)
			}
		})
	}
}

// headsS3 is an S3 whose every object is in class, or whose every HEAD
// fails with err, and that records each key a HEAD asks of.
type headsS3 struct {
	class s3types.StorageClass
	err   error
	heads []string
}

func (f *headsS3) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	f.heads = append(f.heads, aws.ToString(in.Key))
	if f.err != nil {
		return nil, f.err
	}
	return &s3.HeadObjectOutput{StorageClass: f.class, ContentLength: aws.Int64(1 << 30)}, nil
}

func (f *headsS3) RestoreObject(context.Context, *s3.RestoreObjectInput, ...func(*s3.Options)) (*s3.RestoreObjectOutput, error) {
	return nil, errors.New("headsS3: nothing to restore")
}

// TestDownload_JudgesOnlyTheKeysTheRestoreRetrieved_3185 pins round 3 of
// #3185: a restore uses one key set, the chunks of RetrievedTargets, which
// no answer of the destination's probes decides, but for what is kept. Its
// pre-flight retrieves and prices them, and saves them with the job, and
// `restore jobs download` HEADs, prices and counts those and no other. Round
// 2's download judged the chunks of every target but those it kept, by its
// own probe's answers, so with the older name of a case-only rename at the
// destination and a probe that finds case ignored, it HEADed the older
// name's chunk, which the restore hadn't retrieved. It listed that chunk as
// one whose read the restore didn't price, S3 billing it, and a HEAD of it
// that failed counted the superseded file as one a retry reads.
func TestDownload_JudgesOnlyTheKeysTheRestoreRetrieved_3185(t *testing.T) {
	targets := []string{older3185, newer3185}
	for _, tc := range []struct {
		name string
		s3   *headsS3
	}{
		{name: "objects S3 bills each read of", s3: &headsS3{class: s3types.StorageClassStandardIa}},
		{name: "objects it can't HEAD", s3: &headsS3{err: errors.New("cargoship-test 3185: HEAD refused")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dest := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dest, "Readme.md"), []byte("cargoship-test 3185"), 0o600))
			// The restore's pre-flight: the keys no probe's answer decides,
			// priced, as its job records them.
			pre := manifest.NewSelectiveExtractor(caseRename3185(), nil, 0).SetNewestNameWins(true).
				SetExisting(manifest.ExistingSkip)
			retrieved := pre.ChunkKeysForPaths(pre.RetrievedTargets(targets, dest))
			job := &restore.Job{ID: "j3185", ChunkKeys: retrieved, ReadClasses: map[string]string{}}
			for _, k := range retrieved {
				job.ReadClasses[k] = string(s3types.StorageClassStandardIa)
			}

			se, _ := probedExtractor3185(caseProbes3185[0].answer) // the download's probe finds case ignored
			_, keys, reads := downloadReads(se, targets, dest, nil)
			guard := manifest.NewManifestStorageGuard(nil, "b", "", "v2")
			var out bytes.Buffer
			judged := judgeDownload(context.Background(), &out, s3pkg.NewGlacierRestorer(tc.s3, 0), guard, "b", job, keys)
			if _, err := os.Stat(filepath.Join(dest, "README.md")); err != nil {
				// Where the destination tells case apart, the newer name is
				// retrieved and read, so the download HEADs its chunk. (On a
				// macOS volume, Readme.md is README.md too, and is kept.)
				assert.Contains(t, tc.s3.heads, k2Of3185, "the download HEADs the newer name's chunk")
			}
			assert.Subset(t, retrieved, tc.s3.heads, "the download HEADs only keys the restore retrieved")
			assert.Subset(t, retrieved, judged.unchecked)
			assert.NotContains(t, out.String(), "didn't price", "nor says the restore didn't price a read")
			assert.Subset(t, retrieved, se.ChunkKeysForPaths(reads), "the files it reads read only keys the restore retrieved")
			assert.NotContains(t, reads, older3185, "nor is the superseded name among them")
			var retried int64 // each file it reads, where no HEAD answered
			if tc.s3.err != nil {
				retried = int64(len(reads))
			}
			retryable, _ := retryableFiles(se, reads, nil, judged.unchecked)
			assert.Equal(t, retried, retryable, "a retry reads only files it writes")
		})
	}
}

// caseRenameWide3185 is caseRename3185 with more v2 files, each in an
// object of its own, so that more of a download's reads can fail than the
// reasons a RestoreStats keeps (maxRecordedErrors), and extra v2 files
// besides.
func caseRenameWide3185(wide int, extra ...manifest.FileEntry) (*manifest.Manifest, []string) {
	v1 := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "v1", Bucket: "b", CompressionType: "zstd",
		SourcePath: "/src", Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: k1Of3185}},
		Files: []manifest.FileEntry{{Path: older3185, Size: 128, S3Key: k1Of3185}}}
	v2 := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "v2", PreviousManifestID: "v1", Bucket: "b",
		CompressionType: "zstd", SourcePath: "/src", Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: k2Of3185}},
		Files: []manifest.FileEntry{{Path: newer3185, Size: 128, S3Key: k2Of3185}}}
	targets := []string{older3185, newer3185}
	for i := range wide {
		p := fmt.Sprintf("/src/f%02d.bin", i)
		v2.Files = append(v2.Files, manifest.FileEntry{Path: p, Size: 1, S3Key: fmt.Sprintf("uploads/v2/f%02d.bin", i)})
		targets = append(targets, p)
	}
	for _, e := range extra {
		v2.Files = append(v2.Files, e)
		targets = append(targets, e.Path)
	}
	return manifest.MergeChain([]*manifest.Manifest{v2, v1}), targets
}

// TestDownload_StaysReadyWhenOnlyItsUncheckedReadsFail_3185 pins round 4 of
// #3185: a download whose every HEAD fails withholds every read, so each
// file it writes fails, and its job stays ready, to be downloaded again
// once the HEADs pass. Round 3 counted in n, the files that may fail so,
// only those the download writes (WrittenTargets), and not the older name of
// a case-only rename that --newest-name-wins supersedes. But past the
// reasons a RestoreStats keeps, onlyUnchecked still added the files
// superseded to those failed before it compared them with n, so the 21
// that failed, and the 1 superseded, came to more than the 21 it reads, and
// the job was saved failed: its restore, and the retrieval, were to be paid
// for again. A real failure past those still fails the job.
func TestDownload_StaysReadyWhenOnlyItsUncheckedReadsFail_3185(t *testing.T) {
	for _, tc := range []struct {
		name  string
		extra []manifest.FileEntry
		ready bool
	}{
		{name: "only the unchecked reads fail", ready: true},
		{name: "and a file with no object", extra: []manifest.FileEntry{{Path: "/src/gone.txt", Size: 1}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, targets := caseRenameWide3185(20, tc.extra...)
			dest := t.TempDir()
			guard := manifest.NewManifestStorageGuard(nil, "b", "", "v2").FailReads() // as the download's
			se := manifest.NewSelectiveExtractor(m, guard, 0).SetBucket("b").SetNewestNameWins(true).
				SetDestinationProbes(func(*os.Root) (bool, error) { return true, nil }, // case ignored
					func(*os.Root) (bool, error) { return false, nil })
			retrieved := se.ChunkKeysForPaths(se.RetrievedTargets(targets, dest))
			job := &restore.Job{ID: "j3185", ChunkKeys: retrieved, ReadClasses: map[string]string{}}
			for _, k := range retrieved {
				job.ReadClasses[k] = string(s3types.StorageClassStandard)
			}

			skipped, keys, reads := downloadReads(se, targets, dest, nil)
			judged := judgeDownload(context.Background(), io.Discard,
				s3pkg.NewGlacierRestorer(&headsS3{err: errors.New("cargoship-test 3185: HEAD refused")}, 0), guard, "b", job, keys)
			require.ElementsMatch(t, retrieved, judged.unchecked, "each chunk the restore retrieved, the older name's too")
			retryable, _ := retryableFiles(se, reads, nil, judged.unchecked)
			require.Equal(t, int64(21), retryable, "the files the download writes: not the older name")
			stats, err := se.SetKeptTargets(skipped).BatchRestore(context.Background(), targets, dest)
			require.NoError(t, err)
			require.Equal(t, int64(1), stats.Superseded, "the older name")
			require.Equal(t, int64(21+len(tc.extra)), stats.Failed)
			require.Positive(t, stats.FailedUnnamed(len(stats.Errors)), "more failed than the reasons kept")
			assert.Equal(t, tc.ready, downloadStaysReady(stats, judged, retryable, nil),
				"the job stays ready only where each file failed as a read the download withheld")
		})
	}
}

// TestDownload_AMergedFileItDoesntWriteIsNoRetry_3185 pins round 5 of #3185:
// n, the files a download fails that a retry can restore, is one set, of
// the files it writes. Round 4 added to it every merged file, those a prune
// before v0.52.0 merged into the version, which the download refuses unread
// (CompactedRootRefused, #2689 review round 12, 2), taken of every target.
// A merged file the download doesn't write, here the older name of a
// case-only rename that --newest-name-wins supersedes, doesn't fail, so it
// gave n one file of slack: a real failure past the reasons a RestoreStats
// keeps fitted in it, and the job stayed ready on every download.
//
// The 20 reasons kept are of files --skip-existing kept, gone by the time
// they would be read (#2475), which fail in the order of the targets,
// before any read. So the real failure, a file the manifest records no
// object for (#3163), the target after them, is past the reasons kept,
// whatever order the 21 reads the download withholds fail in. The merged
// file is given as CompactedRootRefused gives one: BatchRestore supersedes
// it before it would refuse it, so the restore's counts are those of a
// merged file.
func TestDownload_AMergedFileItDoesntWriteIsNoRetry_3185(t *testing.T) {
	for _, tc := range []struct {
		name  string
		real  bool // a real failure past the reasons kept
		ready bool
	}{
		{name: "and a real failure past the reasons kept", real: true},
		{name: "and no other failure", ready: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var extra []manifest.FileEntry
			var gone []string
			for i := range 20 {
				name := fmt.Sprintf("g%02d.bin", i)
				extra = append(extra, manifest.FileEntry{Path: "/src/" + name, Size: 1, S3Key: "uploads/v2/" + name})
				gone = append(gone, name)
			}
			if tc.real {
				extra = append(extra, manifest.FileEntry{Path: "/src/gone.txt", Size: 1}) // no object
			}
			m, targets := caseRenameWide3185(20, extra...)
			dest := t.TempDir()
			for _, name := range gone {
				require.NoError(t, os.WriteFile(filepath.Join(dest, name), []byte("cargoship-test 3185"), 0o600))
			}
			guard := manifest.NewManifestStorageGuard(nil, "b", "", "v2").FailReads() // as the download's
			se := manifest.NewSelectiveExtractor(m, guard, 0).SetBucket("b").SetNewestNameWins(true).
				SetExisting(manifest.ExistingSkip).
				SetDestinationProbes(func(*os.Root) (bool, error) { return true, nil }, // case ignored
					func(*os.Root) (bool, error) { return false, nil })
			merged := []manifest.RefusedTarget{{Target: older3185, Path: older3185,
				Err: fmt.Errorf("%s: cargoship-test 3185: merged, and its read couldn't tell it is the dataset's", older3185)}}
			retrieved := se.ChunkKeysForPaths(se.RetrievedTargets(targets, dest))
			job := &restore.Job{ID: "j3185", ChunkKeys: retrieved, ReadClasses: map[string]string{}}
			for _, k := range retrieved {
				job.ReadClasses[k] = string(s3types.StorageClassStandard)
			}

			skipped, keys, written := downloadReads(se, targets, dest, merged)
			require.Len(t, skipped, 20, "the files --skip-existing keeps")
			judged := judgeDownload(context.Background(), io.Discard,
				s3pkg.NewGlacierRestorer(&headsS3{err: errors.New("cargoship-test 3185: HEAD refused")}, 0), guard, "b", job, keys)
			require.Len(t, judged.unchecked, 21, "the newer name's chunk and the 20 objects, not the merged file's")
			retryable, refused := retryableFiles(se, written, merged, judged.unchecked)
			require.Equal(t, int64(21), retryable, "the files it writes that read an unchecked object")
			assert.Empty(t, refused, "the merged file isn't one it writes")
			for _, name := range gone {
				require.NoError(t, os.Remove(filepath.Join(dest, name))) // gone by the time they would be read
			}
			stats, err := se.SetKeptTargets(skipped).BatchRestore(context.Background(), targets, dest)
			require.NoError(t, err)
			require.Equal(t, int64(1), stats.Superseded, "the merged file, not written")
			require.Equal(t, int64(20), stats.KeptGone)
			failed := int64(20 + 21)
			if tc.real {
				failed++
			}
			require.Equal(t, failed, stats.Failed, "%v", stats.Errors)
			require.Len(t, stats.Errors, 20)
			for _, r := range stats.Errors {
				require.Contains(t, r, manifest.ErrKeptGone.Error(), "the reasons kept are of the files gone")
			}
			assert.Equal(t, tc.ready, downloadStaysReady(stats, judged, retryable, refused),
				"the job stays ready only where each file failed as one a retry can restore")
		})
	}
}

// TestDownload_NamesEveryMergedFileBeforeItWrites_3185 pins round 7 of
// #3185: before it writes, a download names each of its targets that a
// prune before v0.52.0 merged into the version, whose reads it refuses
// (CompactedRootRefused, #2689 review round 12, 2), in words true of each:
// each one it writes fails, and nothing is fetched for any of them. An
// exact count comes only from the write's own result (MergedRefused). Round
// 6 named only those of the files it then expected to write, as files that
// will fail, and missed one the write still refuses: here one --skip-existing
// kept that is gone by the time it would be read, and one whose name the
// destination refuses (UnwritableTargets). Round 5 named the superseded
// name too, as a file that will fail. The merged files are given as
// CompactedRootRefused gives them.
func TestDownload_NamesEveryMergedFileBeforeItWrites_3185(t *testing.T) {
	const f00, nested = "/src/f00.bin", "/src/d/f.bin"
	caseIgnored := func(*os.Root) (bool, error) { return true, nil }
	failed := func(*os.Root) (bool, error) {
		return true, errors.New("cargoship-test 3185: probe: read-only file system")
	}
	for _, tc := range []struct {
		name   string
		merged string
		probe  func(*os.Root) (bool, error)
		skip   bool   // --skip-existing
		there  string // a file at the destination when the download judges its reads
	}{
		{name: "superseded by a newer name", merged: older3185, probe: caseIgnored},
		{name: "kept when its reads are judged", merged: f00, probe: caseIgnored, skip: true, there: "f00.bin"},
		{name: "the write asks the destination again", merged: older3185, probe: failed},
		{name: "its name refused by the destination", merged: nested, probe: caseIgnored, there: "d"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, targets := caseRenameWide3185(1, manifest.FileEntry{Path: nested, Size: 1, S3Key: "uploads/v2/d/f.bin"})
			dest := t.TempDir()
			if tc.there != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dest, tc.there), []byte("cargoship-test 3185"), 0o600))
			}
			policy := manifest.ExistingRefuse
			if tc.skip {
				policy = manifest.ExistingSkip
			}
			guard := manifest.NewManifestStorageGuard(nil, "b", "", "v2").FailReads() // as the download's
			se := manifest.NewSelectiveExtractor(m, guard, 0).SetBucket("b").SetNewestNameWins(true).SetExisting(policy).
				SetDestinationProbes(tc.probe, func(*os.Root) (bool, error) { return false, nil })
			merged := []manifest.RefusedTarget{{Target: tc.merged, Path: tc.merged,
				Err: fmt.Errorf("%s: cargoship-test 3185: merged, and its read couldn't tell it is the dataset's", tc.merged)}}
			retrieved := se.ChunkKeysForPaths(se.RetrievedTargets(targets, dest))
			job := &restore.Job{ID: "j3185", ChunkKeys: retrieved, ReadClasses: map[string]string{}}
			for _, k := range retrieved {
				job.ReadClasses[k] = string(s3types.StorageClassStandard)
			}

			_, keys, written := downloadReads(se, targets, dest, merged)
			judged := judgeDownload(context.Background(), io.Discard, s3pkg.NewGlacierRestorer(standardS3{}, 0), guard, "b",
				job, keys)
			var out bytes.Buffer
			downloadRefusals(&out, se, written, merged, judged.unchecked)
			assert.Contains(t, out.String(), "⚠️  1 file(s) a prune before v0.52.0 merged into the version can't be read, "+
				"as the read of the manifest couldn't tell each is the dataset's: each one this download writes fails, "+
				"and nothing is requested or fetched for any of them:\n     "+tc.merged+": ", "the file is named")
			assert.NotContains(t, out.String(), "will fail", "with no claim that any count of them fails")
		})
	}
}
