//go:build integration

package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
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
// A write doesn't update a file's access time: the Chtimes here stands in for
// the read an editor makes first. A file written and not read since keeps its
// old access time, and is tiered by it, as it is without a resume.
func rewriteFiles(t *testing.T, src string, _ time.Time) {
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
func refreshAccessTimes(t *testing.T, src string, _ time.Time) {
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

// eachFile calls change for every file under src, by its path, with the
// file's stat before the change.
func eachFile(t *testing.T, src string, change func(p string, info os.FileInfo)) {
	t.Helper()
	entries, err := os.ReadDir(src)
	require.NoError(t, err)
	for _, ent := range entries {
		info, err := ent.Info()
		require.NoError(t, err)
		change(filepath.Join(src, ent.Name()), info)
	}
}

// otherBytes is a body of n bytes unlike any writeTierAged writes.
func otherBytes(n int64) []byte {
	b := []byte(strings.Repeat("x", int(n)))
	copy(b, "cargoship-test resume-1835 another version")
	return b
}

// replaceFiles replaces every file under src with another version of the
// same size, written beside it and renamed over it, as `rsync -a`, `cp -p`,
// `tar x` or `unzip` of another version between two runs does: new bytes and
// a new inode, with the version's modification time, 30 days ago, and an
// access time of now, the write's.
func replaceFiles(t *testing.T, src string, _ time.Time) {
	t.Helper()
	now, then := time.Now(), time.Now().Add(-30*24*time.Hour)
	eachFile(t, src, func(p string, info os.FileInfo) {
		tmp := filepath.Join(src, "."+filepath.Base(p)+".tmp")
		require.NoError(t, os.WriteFile(tmp, otherBytes(info.Size()), 0o600))
		require.NoError(t, os.Chtimes(tmp, now, then))
		require.NoError(t, os.Rename(tmp, p))
	})
}

// moveOverFiles renames another file, from outside the tree, over every file
// under src, as `mv other.dat f.dat` does: another inode, size and
// modification time (30 days ago), accessed now.
func moveOverFiles(t *testing.T, src string, _ time.Time) {
	t.Helper()
	elsewhere := t.TempDir()
	now, then := time.Now(), time.Now().Add(-30*24*time.Hour)
	eachFile(t, src, func(p string, info os.FileInfo) {
		other := filepath.Join(elsewhere, "other-"+filepath.Base(p))
		require.NoError(t, os.WriteFile(other, otherBytes(info.Size()+7), 0o600))
		require.NoError(t, os.Chtimes(other, now, then))
		require.NoError(t, os.Rename(other, p))
	})
}

// renameOverSameStat renames another version of every file under src over
// it, with the same size and the file's own modification time to the
// nanosecond, accessed now, as `rsync -a` or `tar x` of another version built
// with a clamped modification time (SOURCE_DATE_EPOCH, `tar --mtime`) does:
// only the inode tells it from the file the first run read (#1835 review
// round 4, N3). It is written beside the file, so it can't take the replaced
// file's inode.
func renameOverSameStat(t *testing.T, src string, _ time.Time) {
	t.Helper()
	now := time.Now()
	eachFile(t, src, func(p string, info os.FileInfo) {
		tmp := filepath.Join(src, "."+filepath.Base(p)+".tmp")
		require.NoError(t, os.WriteFile(tmp, otherBytes(info.Size()), 0o600))
		require.NoError(t, os.Chtimes(tmp, now, info.ModTime()))
		require.NoError(t, os.Rename(tmp, p))
		after, err := os.Stat(p)
		require.NoError(t, err)
		require.Equal(t, info.ModTime().UnixNano(), after.ModTime().UnixNano(), "the probe keeps the modification time: %s", p)
		require.Equal(t, info.Size(), after.Size(), p)
		require.False(t, os.SameFile(info, after), "the probe replaces the file: %s", p)
	})
}

// touchBackFiles edits every file under src in place, with new bytes of the
// same size, and then sets its modification time back, as an edit followed by
// `touch -m -d <old>` does: the same inode and size, and another modification
// time, 30 days ago. The access time of now stands in for the edit's read, as
// in rewriteFiles.
func touchBackFiles(t *testing.T, src string, _ time.Time) {
	t.Helper()
	now, then := time.Now(), time.Now().Add(-30*24*time.Hour)
	eachFile(t, src, func(p string, info os.FileInfo) {
		f, err := os.OpenFile(p, os.O_WRONLY, 0)
		require.NoError(t, err)
		_, err = f.WriteAt(otherBytes(info.Size()), 0)
		require.NoError(t, err)
		require.NoError(t, f.Close())
		require.NoError(t, os.Chtimes(p, now, then))
	})
}

// editBehindClock appends to every file under src, with a modification time
// by a clock 10 minutes behind this machine's while the first run, which
// started at start, was going on, as an edit on a NAS whose clock is behind
// does after the first run's scan reached the file: the same inode, another
// size, and a modification time before start. The access time of now stands
// in for the edit's read, as in rewriteFiles.
func editBehindClock(t *testing.T, src string, start time.Time) {
	t.Helper()
	now := time.Now()
	eachFile(t, src, func(p string, _ os.FileInfo) {
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0)
		require.NoError(t, err)
		_, err = f.WriteString("cargoship-test resume-1835 edited on the NAS\n")
		require.NoError(t, err)
		require.NoError(t, f.Close())
		require.NoError(t, os.Chtimes(p, now, start.Add(-10*time.Minute).Add(time.Second)))
	})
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
//     N-b: a second added file has an old access time, and is tiered cold by
//     it.
//
// #1835 re-review (I1'): the modification time against the first run's start
// can't tell a file only read since from one replaced, or rewritten and given
// an old modification time, and then read. Each of these four was tiered by
// the time recorded for the file it replaced, an archive class, where without
// a resume it is STANDARD: a replace by another version (rsync -a, cp -p, tar
// x), a rename over it, an edit followed by `touch -m -d <old>`, and an edit
// during the first run on a NAS whose clock is 10 minutes behind. The record
// now applies only to the file it was made of: the same modification time,
// size and identity.
//
// #1835 review round 4: create upload --resume loaded the records with no
// bound, so it applied none of them (I1). A replace that keeps the file's
// size and modification time is told by its identity alone (N3).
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
		// #1835 review round 4: it loaded the records, with no bound, so it
		// applied none of them.
		{"create upload --resume", func(t *testing.T, src, prefix, id string) (string, error) {
			return e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
		}},
	}
	between := []struct {
		name    string
		touch   func(t *testing.T, src string, start time.Time)
		written bool // every file is then tiered by its own stat: now
		// keepsStored: each file keeps its size, modification time and bytes,
		// so the resume skips the chunk the first run stored as unchanged
		// (resumeIndex.storedChunkFor), and its files stay in the class that
		// run stored them in. Only a file the resume uploads is tiered again.
		keepsStored bool
	}{
		{"read between the runs", refreshAccessTimes, false, true},
		{"written between the runs", rewriteFiles, true, false},
		{"replaced by another version between the runs", replaceFiles, true, false},
		{"moved over between the runs", moveOverFiles, true, false},
		// #2369: the replacement keeps the size and modification time, but
		// not the bytes. The resume re-reads the stored file, finds it
		// changed against its checksum, and uploads it again, tiered by its
		// own stat. It skipped the chunk, and kept the replaced bytes.
		{"replaced with the same size and modification time between the runs", renameOverSameStat, true, false},
		{"edited and touched back between the runs", touchBackFiles, true, false},
		{"edited during the first run under a clock behind", editBehindClock, true, false},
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
				refreshAccessTimes(t, src, time.Time{})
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
				partial, err := manifest.DownloadPartialManifestFromS3(context.Background(), e.s3, e.bucket, prefix, id)
				require.NoError(t, err)
				stored := map[string]bool{}
				for _, sf := range partial.Files {
					if sf.S3Key != "" {
						stored[filepath.Base(filepath.FromSlash(sf.Path))] = true
					}
				}
				require.True(t, len(stored) > 0 && len(stored) < len(first),
					"the first run stores some files and holds the rest: %d of %d stored", len(stored), len(first))
				if b.keepsStored {
					for _, f := range first {
						if stored[f.name] {
							want[f.name] = f.class
						}
					}
				}
				state, err := resume.LoadState(id)
				require.NoError(t, err)
				require.NotNil(t, state.Settings)
				require.NotNil(t, state.Settings.Tier)
				// The interrupted run's state records the access time each file
				// it didn't store was tiered by, the one before the read, and the
				// file it read: its modification time, size and identity (#1835
				// re-review). #1851: a stored file's record goes once the partial
				// manifest records it, since the resume doesn't upload it again.
				recorded := pipeline.RecordedAccessesFrom(state.Settings.Tier.AccessRecords)
				require.Len(t, recorded, len(first)-len(stored), "%v", state.Settings.Tier.AccessRecords)
				for p, at := range prior {
					r, ok := recorded[filepath.Base(p)]
					if stored[filepath.Base(p)] {
						assert.False(t, ok, "a stored file's record goes: %s", p)
						continue
					}
					require.True(t, ok, p)
					info, err := os.Stat(p)
					require.NoError(t, err)
					assert.Equal(t, at.Unix(), r.AccessTime.Unix(), "the access time before the read: %s", p)
					assert.Equal(t, info.ModTime().UnixNano(), r.ModTime.UnixNano(), p)
					assert.Equal(t, info.Size(), r.Size, p)
					assert.NotEmpty(t, r.ID, p)
				}

				b.touch(t, src, state.StartTime)
				// New since the first run: accessed now, modified long ago.
				added := filepath.Join(src, "added.dat")
				require.NoError(t, os.WriteFile(added, []byte("cargoship-test resume-1825 added\n"), 0o600))
				require.NoError(t, os.Chtimes(added, time.Now(), time.Now().Add(-400*24*time.Hour)))
				want["added.dat"] = cargoconfig.StorageClassStandard
				// N-b: new since the first run, and accessed 120 days ago.
				addedCold := filepath.Join(src, "added-cold.dat")
				require.NoError(t, os.WriteFile(addedCold, []byte("cargoship-test resume-1825 added, cold\n"), 0o600))
				coldAt := time.Now().Add(-120 * 24 * time.Hour)
				require.NoError(t, os.Chtimes(addedCold, coldAt, coldAt))
				want["added-cold.dat"] = cargoconfig.StorageClassGlacier

				out, err := path.resume(t, src, prefix, id)
				require.NoError(t, err, out)
				assert.Equal(t, want, e.classOfEachFile(t, prefix),
					"each file read since in the class the first run tiered it in; each written since, and the new one, by its own access time")
			})
		}
	}
}

// TestResume_AutoTierKeepsTheStoredClassOfAFileItUploadsAgain pins #1955
// review round 2, F1, through each resume command, under youngest-file, the
// CLI's default, and tier-aware. TestResume_AutoTierKeepsFirstScanAccessTimes
// runs tier-aware only: under youngest-file its four small files share one
// chunk, so its first run can't store some and hold the rest. Here every file
// was last read 400 days ago, and the first run packs them two to a 5 MiB
// chunk, stores the first chunk and holds the rest.
//
// A resume chunks the whole source again, and skips a stored chunk only when
// one of its own holds exactly that chunk's files. One stored file is removed
// here, and every file read, before the resume, so it uploads the other
// stored file again, whose record #1851 dropped. Under youngest-file that
// file was tiered by its access time now, and its chunk went to STANDARD.
// Every object is DEEP_ARCHIVE now, as the first run stored them.
func TestResume_AutoTierKeepsTheStoredClassOfAFileItUploadsAgain(t *testing.T) {
	e := newUploadEmulator(t)
	paths := []struct {
		name   string
		resume func(t *testing.T, src, prefix, id, strategy string) (string, error)
	}{
		{"cargoship resume", func(t *testing.T, _, _, id, _ string) (string, error) {
			return runResumeCmd(t, id)
		}},
		{"upload --resume", func(t *testing.T, src, prefix, _, strategy string) (string, error) {
			return e.upload(t, src, prefix, "--resume", "--auto-tier", "--yes", "--tier-strategy", strategy)
		}},
		{"create upload --resume", func(t *testing.T, src, prefix, id, _ string) (string, error) {
			return e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
		}},
	}
	for _, strategy := range []string{"youngest-file", "tier-aware"} {
		for _, path := range paths {
			t.Run(strategy+", "+path.name, func(t *testing.T) {
				src := t.TempDir()
				old := time.Now().Add(-400 * 24 * time.Hour)
				var names []string
				for i := range 8 {
					name := fmt.Sprintf("f%d.dat", i)
					p := filepath.Join(src, name)
					body := fmt.Sprintf("cargoship-test resume-1955 %s\n", name) + strings.Repeat("x", 2<<20)
					require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
					require.NoError(t, os.Chtimes(p, old, old))
					names = append(names, name)
				}
				prefix := fmt.Sprintf("resume-1955-%d", time.Now().UnixNano())
				id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
				e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) {
					cfg.TierSelector = &pipeline.StorageTierSelector{
						Enabled: true, DefaultClass: "STANDARD",
						HotDays: 30, ColdDays: 90, ArchiveDays: 180, FallbackToMtime: true,
					}
					cfg.TierChunkingStrategy = strategy
					cfg.ForceChunkSizeMB = 5 // two files to a chunk
				})
				partial, err := manifest.DownloadPartialManifestFromS3(context.Background(), e.s3, e.bucket, prefix, id)
				require.NoError(t, err)
				stored := map[string]bool{}
				for _, sf := range partial.Files {
					if sf.S3Key != "" {
						stored[filepath.Base(filepath.FromSlash(sf.Path))] = true
					}
				}
				require.True(t, len(stored) > 1 && len(stored) < len(names),
					"the first run stores a chunk of several files and holds the rest: %d of %d stored", len(stored), len(names))
				var removed string
				for _, name := range names {
					if stored[name] {
						removed = name
						break
					}
				}
				require.NoError(t, os.Remove(filepath.Join(src, removed)))
				refreshAccessTimes(t, src, time.Time{})

				out, err := path.resume(t, src, prefix, id, strategy)
				require.NoError(t, err, out)
				classes := e.classOfEachFile(t, prefix)
				for _, name := range names {
					if name == removed {
						continue
					}
					assert.Equal(t, cargoconfig.StorageClassDeepArchive, classes[name],
						"%s, stored: %v, in the class the first run stored it in", name, stored[name])
				}
			})
		}
	}
}
