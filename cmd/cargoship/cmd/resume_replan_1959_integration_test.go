//go:build integration

package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// replanResumes are the resumes that took the change set of an interrupted
// incremental upload from its local state (ApplyUploadSettings).
var replanResumes = []struct {
	name   string
	resume func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error)
}{
	{"cargoship resume", func(t *testing.T, _ *uploadEmulator, _, _, id string) (string, error) {
		return runResumeCmd(t, id)
	}},
	{"create upload --resume", func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error) {
		return runCreateUploadDirs(t, e, src, "--prefix", prefix, "--resume", "--upload-id", id)
	}},
}

// snapshotTree returns the content of each file of src, a flat directory.
func snapshotTree(t *testing.T, src string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(src)
	require.NoError(t, err)
	out := make(map[string]string, len(entries))
	for _, ent := range entries {
		b, err := os.ReadFile(filepath.Join(src, ent.Name()))
		require.NoError(t, err)
		out[ent.Name()] = string(b)
	}
	return out
}

// interruptedThirdVersion stores two versions of a source under prefix, then
// changes two chunks' worth of its files and interrupts an incremental upload
// of them, version 3, once its first chunk is stored. trackDeletes makes it a
// sync's that records deletions. It returns the source, the upload, the
// version it builds on, and the source as version 2 had it.
func interruptedThirdVersion(t *testing.T, e *uploadEmulator, prefix string, trackDeletes bool) (src, id, parent string,
	second map[string]string) {
	t.Helper()
	v := newTwoVersions(t, e, prefix)
	second = snapshotTree(t, v.src)
	changed := rewriteVersion(t, v.src, "v3")
	id = fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, v.src, prefix, id, func(cfg *pipeline.PipelineConfig) {
		cfg.SyncType, cfg.PreviousUploadID = manifest.SyncTypeIncremental, v.parent
		cfg.IncludeOnlyFiles = changed
		cfg.DatasetID, cfg.VersionOrdinal = v.datasetID, 3
		cfg.AllowMixedRoots = new(bool)
		if trackDeletes {
			cfg.TrackDeletes, cfg.SyncCycle = new(true), resume.CycleSync
		}
	})
	return v.src, id, v.parent, second
}

// TestResumes_AFileRenamedBeforeTheResumeIsStoredByItsNewName pins #1959
// review round 1, F1. `cargoship resume` and `create upload --resume` took the
// files to store from the interrupted run's plan. A stored file renamed
// before the resume was then left out under its old name, as one the source
// no longer has, and not stored under its new one, so the version held its
// content under neither. The resume now plans again against the version it
// builds on, as `upload --resume --incremental` does: the version stores
// the file under its new name, and, for a sync that records deletions,
// records the old one deleted; otherwise a restore shows the old name's
// content of the version before, as an uninterrupted run would leave it.
func TestResumes_AFileRenamedBeforeTheResumeIsStoredByItsNewName(t *testing.T) {
	for _, rc := range replanResumes {
		for _, track := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, track deletes %v", rc.name, track), func(t *testing.T) {
				e := newUploadEmulator(t)
				prefix := fmt.Sprintf("resume-replan-1959-%d", time.Now().UnixNano())
				src, id, _, second := interruptedThirdVersion(t, e, prefix, track)

				partial, err := manifest.DownloadPartialManifestFromS3(context.Background(), e.s3, e.bucket, prefix, id)
				require.NoError(t, err)
				var stored string
				for _, fe := range partial.Files {
					if fe.S3Key != "" {
						stored = filepath.Base(fe.Path)
						break
					}
				}
				require.NotEmpty(t, stored, "the interrupted upload must have stored a file")
				renamed := "r-" + stored
				require.NoError(t, os.Rename(filepath.Join(src, stored), filepath.Join(src, renamed)))

				out, err := rc.resume(t, e, src, prefix, id)
				require.NoError(t, err, out)
				assert.Contains(t, out, "changed since upload "+id+" was interrupted", "the plan made again is said")

				want := snapshotTree(t, src)
				if !track {
					want[stored] = second[stored] // the version before's, which this one doesn't change
				}
				got := restoredTree(t, e, prefix, id)
				assert.Equal(t, want[renamed], got[renamed], "the renamed file is stored by its new name")
				_, has := got[stored]
				assert.Equal(t, !track, has, "the old name, recorded deleted by a sync that records deletions")
				assert.Equal(t, want, got, "a restore is the source as an uninterrupted run would have stored it")
			})
		}
	}
}

// TestResumes_RefusedWhenTheSourceHasNoneOfItsFiles pins #1959 review round
// 1's refusal on the commands' side. A resume whose source holds none of the
// files the interrupted run was storing, a volume that isn't mounted or an
// emptied directory, left them out and deleted what held them; an
// incremental one stored a version with nothing in it. It now exits 1
// before it stores or deletes anything, names the root and the way on, and
// keeps the resume state. Round 2: `upload --resume --incremental` too, and
// each names the command to run again once the source is right.
func TestResumes_RefusedWhenTheSourceHasNoneOfItsFiles(t *testing.T) {
	type refusal struct {
		name  string
		setup func(t *testing.T, e *uploadEmulator, prefix string) (src, id string)
		run   func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error)
		want  func(src, id string) []string
	}
	incremental := func(t *testing.T, e *uploadEmulator, prefix string) (string, string) {
		src, id, _, _ := interruptedThirdVersion(t, e, prefix, false)
		return src, id
	}
	full := func(t *testing.T, e *uploadEmulator, prefix string) (string, string) {
		src := interruptedSource(t)
		id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
		e.interruptedPipelineUpload(t, src, prefix, id, "")
		return src, id
	}
	noneThere := func(src, id string) []string {
		return []string{"and none of them is there now", " from " + filepath.ToSlash(src) + ",",
			"then run the same command again", "`cargoship resume clean " + id + "`"}
	}
	// noneLeft is the refusal of an incremental resume, which says to run
	// again what again names.
	noneLeft := func(again func(id string) string) func(src, id string) []string {
		return func(src, id string) []string {
			return []string{"resume refused: none of the 2000 files upload " + id + " was storing is in " + src + " now",
				"then run " + again(id) + " again", "`cargoship resume clean " + id + "`"}
		}
	}
	againBy := map[string]func(id string) string{
		"cargoship resume":       func(id string) string { return "`cargoship resume " + id + "`" },
		"create upload --resume": func(string) string { return "the same `cargoship create upload --resume` command" },
	}
	cases := []refusal{
		{name: "upload --resume, a full upload", setup: full, want: noneThere,
			run: func(t *testing.T, e *uploadEmulator, src, prefix, _ string) (string, error) {
				return e.upload(t, src, prefix, "--resume")
			}},
	}
	for _, rc := range replanResumes {
		cases = append(cases, refusal{name: rc.name + ", a full upload", setup: full, run: rc.resume, want: noneThere})
	}
	for _, rc := range replanResumes {
		require.Contains(t, againBy, rc.name)
		cases = append(cases, refusal{name: rc.name + ", an incremental upload", setup: incremental, run: rc.resume,
			want: noneLeft(againBy[rc.name])})
	}
	// #1959 review round 2 (Medium): it found no change, and removed the
	// state, saying the upload had nothing left to upload.
	cases = append(cases, refusal{name: "upload --resume --incremental, an incremental upload", setup: incremental,
		run: func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error) {
			st, err := resume.LoadState(id)
			require.NoError(t, err)
			return e.upload(t, src, prefix, "--resume", "--incremental", "--prev-manifest",
				e.prevManifestFile(t, prefix, st.Settings.PreviousUploadID))
		},
		want: noneLeft(func(string) string { return "the same `cargoship upload --resume --incremental` command" })})
	// #1959 review round 3 (Low 2): a sync that tracks deletes says how many
	// files of the version it builds on are gone, and to run the sync again,
	// which records them deleted, once the upload is cleared away.
	type tracked struct {
		parent string
		files  int
	}
	trackedBy := map[string]tracked{}
	for _, rc := range replanResumes {
		cases = append(cases, refusal{name: rc.name + ", a sync that tracks deletes",
			setup: func(t *testing.T, e *uploadEmulator, prefix string) (string, string) {
				src, id, parent, second := interruptedThirdVersion(t, e, prefix, true)
				trackedBy[id] = tracked{parent: parent, files: len(second)}
				return src, id
			},
			run: rc.resume,
			want: func(src, id string) []string {
				tr := trackedBy[id]
				return append(noneLeft(againBy[rc.name])(src, id),
					fmt.Sprintf("and %d files of upload %s, the version it builds on, are gone from it", tr.files, tr.parent),
					"delete what it stored with `cargoship delete s3://",
					"and run `cargoship sync` again, which records them deleted")
			}})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("resume-none-1959-%d", time.Now().UnixNano())
			src, id := tc.setup(t, e, prefix)
			before := e.keys(t, prefix+"/uploads/"+id)
			require.NoError(t, os.Rename(src, src+".away"))
			require.NoError(t, os.Mkdir(src, 0o750))

			out, err := tc.run(t, e, src, prefix, id)
			require.Error(t, err, out)
			for _, w := range tc.want(src, id) {
				assert.ErrorContains(t, err, w)
			}
			assert.ErrorContains(t, err, "nothing was stored or deleted, and the resume state is kept")
			assert.ElementsMatch(t, before, e.keys(t, prefix+"/uploads/"+id), "nothing is stored or deleted")
			_, serr := resume.LoadState(id)
			assert.NoError(t, serr, "the local resume state is kept")
		})
	}
}
