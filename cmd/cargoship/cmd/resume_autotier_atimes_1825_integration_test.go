//go:build integration

package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// tierAgedFile is a file of an --auto-tier tree: its name, how long since it
// was accessed, and the class --auto-tier's default thresholds (30, 90 and 180
// days) store it in for that.
type tierAgedFile struct {
	name  string
	age   time.Duration
	class cargoconfig.StorageClass
}

// writeTierAged writes f under src with its access and modification times
// f.age ago, and a body of its own size.
func writeTierAged(t *testing.T, src string, i int, f tierAgedFile) {
	t.Helper()
	p := filepath.Join(src, f.name)
	body := fmt.Sprintf("cargoship-test resume-1825 %s %0*d\n", f.name, 100*(i+1), 0)
	require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
	at := time.Now().Add(-f.age)
	require.NoError(t, os.Chtimes(p, at, at))
}

// rewriteFiles writes every file under src again, with new bytes, and sets
// its access and modification times to now, as an edit between two runs does.
func rewriteFiles(t *testing.T, src string) {
	t.Helper()
	entries, err := os.ReadDir(src)
	require.NoError(t, err)
	now := time.Now()
	for _, ent := range entries {
		p := filepath.Join(src, ent.Name())
		body, err := os.ReadFile(p)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(p, append(body, "cargoship-test resume-1825 edited\n"...), 0o600))
		require.NoError(t, os.Chtimes(p, now, now))
	}
}

// refreshAccessTimes sets the access time of every file under src to now and
// keeps its modification time, as Spotlight's importer, a backup tool or an
// antivirus scan reading the source between two runs does.
func refreshAccessTimes(t *testing.T, src string) {
	t.Helper()
	entries, err := os.ReadDir(src)
	require.NoError(t, err)
	now := time.Now()
	for _, ent := range entries {
		info, err := ent.Info()
		require.NoError(t, err)
		require.NoError(t, os.Chtimes(filepath.Join(src, ent.Name()), now, info.ModTime()))
	}
}

// TestResume_AutoTierKeepsFirstScanAccessTimes pins #1825. A resumed
// --auto-tier upload tiered each file it hadn't stored by the file's access
// time at the resume's scan. A read between the interrupted run and the resume
// that refreshed the access times (here, set to now) made every one of them
// STANDARD, at a cost the first run's tier plan didn't have. The interrupted
// run's state now records the access times its scan tiered the files by, and a
// resume tiers each file by its recorded time: the same class the first run
// put it in. A file new since the first run is tiered by its own access time.
//
// #1835 review:
//   - I1: a file written between the runs was tiered by the time recorded
//     before the write, so an edited file went to the archive classes. A
//     write is a real access: a file modified after the first run started is
//     tiered by its own stat.
//   - N1: the first run tiers a file the shard estimate read by its access
//     time before that read (PriorAccessTimes, #1539), and the state must
//     record that time, not the refreshed one its stat gave. The first run's
//     prior times are the setup's here, and the files are read before it.
//   - The added file has an access time of now and an old modification time,
//     so it is tiered by its own access time, not by its modification time.
func TestResume_AutoTierKeepsFirstScanAccessTimes(t *testing.T) {
	e := newUploadEmulator(t)
	first := []tierAgedFile{
		{"archive.dat", 400 * 24 * time.Hour, cargoconfig.StorageClassDeepArchive},
		{"cold.dat", 120 * 24 * time.Hour, cargoconfig.StorageClassGlacier},
		{"warm.dat", 45 * 24 * time.Hour, cargoconfig.StorageClassStandardIA},
		{"hot.dat", time.Hour, cargoconfig.StorageClassStandard},
	}
	paths := []struct {
		name   string
		resume func(t *testing.T, src, prefix, id string) (string, error)
	}{
		{"cargoship resume", func(t *testing.T, _, _, id string) (string, error) {
			return runResumeCmd(t, id)
		}},
		{"upload --resume", func(t *testing.T, src, prefix, _ string) (string, error) {
			return e.upload(t, src, prefix, "--resume", "--auto-tier", "--yes", "--tier-strategy", "tier-aware")
		}},
	}
	between := []struct {
		name    string
		touch   func(t *testing.T, src string)
		written bool // every file is then tiered by its own stat: now
	}{
		{"read between the runs", refreshAccessTimes, false},
		{"written between the runs", rewriteFiles, true},
	}
	for _, path := range paths {
		for _, b := range between {
			t.Run(path.name+", "+b.name, func(t *testing.T) {
				src := t.TempDir()
				want := map[string]cargoconfig.StorageClass{}
				prior := pipeline.AccessTimes{}
				for i, f := range first {
					writeTierAged(t, src, i, f)
					info, err := os.Stat(filepath.Join(src, f.name))
					require.NoError(t, err)
					at, _, _, err := pipeline.GetFileTimes(info)
					require.NoError(t, err)
					prior[filepath.Join(src, f.name)] = at
					want[f.name] = f.class
					if b.written {
						want[f.name] = cargoconfig.StorageClassStandard
					}
				}
				// The shard estimate's read before the first run's scan.
				refreshAccessTimes(t, src)
				prefix := fmt.Sprintf("resume-1825-%d", time.Now().UnixNano())
				id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
				// A chunk for each tier, so the first is stored and the rest held.
				e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) {
					cfg.TierSelector = &pipeline.StorageTierSelector{
						Enabled: true, DefaultClass: "STANDARD",
						HotDays: 30, ColdDays: 90, ArchiveDays: 180, FallbackToMtime: true,
						PriorAccessTimes: prior,
					}
					cfg.TierChunkingStrategy = "tier-aware"
				})
				state, err := resume.LoadState(id)
				require.NoError(t, err)
				require.NotNil(t, state.Settings)
				require.NotNil(t, state.Settings.Tier)
				recorded := map[string]int64{}
				for p, at := range prior {
					recorded[filepath.Base(p)] = at.Unix()
				}
				assert.Equal(t, recorded, state.Settings.Tier.AccessTimes,
					"the interrupted run's state records the access time each file was tiered by: the one before the read")

				b.touch(t, src)
				// New since the first run: accessed now, modified long ago.
				added := filepath.Join(src, "added.dat")
				require.NoError(t, os.WriteFile(added, []byte("cargoship-test resume-1825 added\n"), 0o600))
				require.NoError(t, os.Chtimes(added, time.Now(), time.Now().Add(-400*24*time.Hour)))
				want["added.dat"] = cargoconfig.StorageClassStandard

				out, err := path.resume(t, src, prefix, id)
				require.NoError(t, err, out)
				assert.Equal(t, want, e.classOfEachFile(t, prefix),
					"each file read since in the class the first run tiered it in; each written since, and the new one, by its own access time")
			})
		}
	}
}
