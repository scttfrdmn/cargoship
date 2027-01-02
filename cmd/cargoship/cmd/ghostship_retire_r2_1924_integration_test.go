//go:build integration

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestGhostshipRun_LogsAStateItCantRead pins #1906 for the agent's listing
// of the states (#1924 review round 2): a state file that can't be read was
// skipped with a warning printed raw on stderr, outside the agent's log, at
// each listing. It is logged at WARN, once a cycle.
func TestGhostshipRun_LogsAStateItCantRead(t *testing.T) {
	a := newRetireAgent1907(t, "gs-skipped-1924")
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
	path := filepath.Join(dir, id+resume.StateFileExtension)
	require.NoError(t, os.WriteFile(path, []byte("{cargoship-test 1924"), 0o600))
	t.Cleanup(func() { _ = os.Remove(path) })

	t.Setenv("AWS_ENDPOINT_URL", substrateURL)
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)
	out, err := runGhostship(t, a.args...)
	require.NoError(t, err, out)
	assert.Equal(t, 1, strings.Count(out, "upload_id="+id), "logged once in the cycle:\n%s", out)
	assert.Contains(t, out, "level=WARN msg=\"a local resume state can't be read, so it is skipped\"")
}

// retireParams1924 is a watch path's params for a writer of its own, in the
// emulator's bucket.
func retireParams1924(t *testing.T, e *uploadEmulator, name string) syncRunParams {
	t.Helper()
	w := fmt.Sprintf("%s-%x", name, time.Now().UnixNano())
	return syncRunParams{bucket: e.bucket, prefix: "base-1924/writers/" + w, writerID: w, sourcePath: t.TempDir(), s3Client: e.s3}
}

// summary1924 is the listed state of a failed cycle of p, last saved at
// saved.
func summary1924(p syncRunParams, id string, saved time.Time) resume.StateSummary {
	return resume.StateSummary{UploadID: id, StartTime: saved, LastSave: saved, SourceDir: p.sourcePath, Bucket: p.bucket,
		Prefix: p.prefix, Cycle: resume.CycleGhostship, WriterID: p.writerID}
}

// storeChunk1924 stores a chunk under p's upload id, as a cycle that failed
// after its first chunk leaves.
func storeChunk1924(t *testing.T, e *uploadEmulator, p syncRunParams, id string) {
	t.Helper()
	e.putObject(t, manifest.UploadsPrefix(p.prefix)+id+"/chunk-0000.tar.zst", "cargoship-test 1924 r2")
}

// tempList1924 is a list of unfinished uploads saved in a directory of its
// own.
func tempList1924(t *testing.T) *unfinishedUploads {
	t.Helper()
	u, _, err := loadUnfinishedUploadsAt(filepath.Join(t.TempDir(), "unfinished-uploads.json"))
	require.NoError(t, err)
	return u
}

// TestRetireCycleStates_RecordsTheUploadFirst pins #1924 review round 2's
// F2. The agent removed a failed cycle's state, then recorded its upload: an
// agent stopped between the two lost the record of the upload, and a list it
// couldn't save dropped it, with its objects billed and nothing pointing at
// them. It records and saves the upload first. One whose list can't be
// saved keeps its state, and one whose state can't be removed stays
// recorded.
func TestRetireCycleStates_RecordsTheUploadFirst(t *testing.T) {
	e := newUploadEmulator(t)
	p := retireParams1924(t, e, "gs-f2-1924")
	now := time.Now()
	old := now.Add(-time.Hour)
	completed := cycleRun{p: p, completed: true}

	t.Run("recorded, then removed", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "unfinished-uploads.json")
		u, _, err := loadUnfinishedUploadsAt(path)
		require.NoError(t, err)
		storeChunk1924(t, e, p, "f2-a")
		states := &failedCycleStates{all: []resume.StateSummary{summary1924(p, "f2-a", old)}}
		var onDisk []string
		retired, errs := retireCycleStates(context.Background(), completed, states, u, now, func(string) error {
			saved, _, err := loadUnfinishedUploadsAt(path)
			require.NoError(t, err)
			for _, r := range saved.Uploads {
				onDisk = append(onDisk, r.UploadID)
			}
			return nil
		})
		require.Empty(t, errs)
		require.Len(t, retired, 1)
		assert.Equal(t, "f2-a", retired[0].UploadID)
		assert.Equal(t, []string{"f2-a"}, onDisk, "the upload was saved before its state was removed")
		assert.Empty(t, states.of(p), "and the state is forgotten")
	})

	t.Run("a list that can't be saved keeps the state", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "ghostship")
		u, _, err := loadUnfinishedUploadsAt(filepath.Join(dir, "unfinished-uploads.json"))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(dir, []byte("cargoship-test 1924: the list can't be saved"), 0o600))
		storeChunk1924(t, e, p, "f2-b")
		states := &failedCycleStates{all: []resume.StateSummary{summary1924(p, "f2-b", old)}}
		deleted := false
		retired, errs := retireCycleStates(context.Background(), completed, states, u, now, func(string) error {
			deleted = true
			return nil
		})
		assert.False(t, deleted, "the state is kept")
		assert.Empty(t, retired)
		require.Len(t, errs, 1)
		assert.ErrorContains(t, errs[0], "keep the resume state of failed cycle f2-b, whose upload can't be recorded")
		assert.Empty(t, u.Uploads, "nor is the upload in the list in memory")
		assert.Len(t, states.of(p), 1, "it is still held")
	})

	t.Run("a state that can't be removed stays recorded", func(t *testing.T) {
		u := tempList1924(t)
		storeChunk1924(t, e, p, "f2-c")
		states := &failedCycleStates{all: []resume.StateSummary{summary1924(p, "f2-c", old)}}
		retired, errs := retireCycleStates(context.Background(), completed, states, u, now, func(string) error {
			return errors.New("cargoship-test 1924: read-only")
		})
		assert.Empty(t, retired, "it isn't retired")
		require.Len(t, errs, 1)
		assert.ErrorContains(t, errs[0], "retire the resume state of failed cycle f2-c")
		require.Len(t, u.Uploads, 1, "its upload stays recorded")
		assert.Equal(t, "f2-c", u.Uploads[0].UploadID)
		assert.Len(t, states.of(p), 1, "it is still held")
	})
}

// TestRetireCycleStates_LeavesAStateSavedLately pins #1924 review round 2's
// addition from #1729: a resume in progress saves its state every 30 s, and
// the agent retired it under the resume, whose next save wrote it back. A
// state saved within retireQuietPeriod is left alone.
func TestRetireCycleStates_LeavesAStateSavedLately(t *testing.T) {
	e := newUploadEmulator(t)
	p := retireParams1924(t, e, "gs-quiet-1924")

	t.Run("the bound", func(t *testing.T) {
		now := time.Now()
		states := &failedCycleStates{all: []resume.StateSummary{
			summary1924(p, "lately", now.Add(-retireQuietPeriod+time.Second)),
			summary1924(p, "quiet", now.Add(-retireQuietPeriod)),
		}}
		var deleted []string
		_, errs := retireCycleStates(context.Background(), cycleRun{p: p, completed: true}, states, tempList1924(t), now,
			func(id string) error {
				deleted = append(deleted, id)
				return nil
			})
		require.Empty(t, errs)
		assert.Equal(t, []string{"quiet"}, deleted, "only the state not saved lately is retired")
		assert.Equal(t, 1, states.held(p.writerID), "the other is held")
	})

	t.Run("a state saved just now", func(t *testing.T) {
		id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
		storeChunk1924(t, e, p, id)
		require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, StartTime: time.Now(), SourceDir: p.sourcePath,
			Bucket: p.bucket, Prefix: p.prefix, Settings: &resume.UploadSettings{Cycle: resume.CycleGhostship, WriterID: p.writerID}}))
		t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })
		states, _, err := listFailedCycleStates()
		require.NoError(t, err)
		u := tempList1924(t)
		retireFailedCycles(context.Background(), slog.New(slog.DiscardHandler), []cycleRun{{p: p, completed: true}}, states, u)
		assert.True(t, resume.StateExists(id), "a state saved just now, as a running resume saves it, is kept")
		assert.Empty(t, u.Uploads)
	})
}

// TestRetireCycleStates_Mutants pins three of retireCycleStates' choices,
// each of which a test passed without (#1924 review round 2, N1): a dry run
// retires nothing, an upload that stored nothing isn't recorded, and one
// whose listing fails is. The #3177 review, round 3, 3: with no delete
// advised for it, as it isn't among those retired, and the failure named.
func TestRetireCycleStates_Mutants(t *testing.T) {
	e := newUploadEmulator(t)
	now := time.Now()
	old := now.Add(-time.Hour)

	t.Run("a dry run retires nothing", func(t *testing.T) {
		p := retireParams1924(t, e, "gs-dry-1924")
		storeChunk1924(t, e, p, "dry")
		p.dryRun = true
		states := &failedCycleStates{all: []resume.StateSummary{summary1924(p, "dry", old)}}
		u := tempList1924(t)
		retired, errs := retireCycleStates(context.Background(), cycleRun{p: p, completed: true}, states, u, now,
			func(id string) error {
				t.Errorf("a dry run removed the state of %s", id)
				return nil
			})
		assert.Empty(t, errs)
		assert.Empty(t, retired)
		assert.Empty(t, u.Uploads)
	})

	t.Run("an upload that stored nothing isn't recorded", func(t *testing.T) {
		p := retireParams1924(t, e, "gs-nothing-1924")
		states := &failedCycleStates{all: []resume.StateSummary{summary1924(p, "nothing", old)}}
		u := tempList1924(t)
		var deleted []string
		retired, errs := retireCycleStates(context.Background(), cycleRun{p: p, completed: true}, states, u, now,
			func(id string) error {
				deleted = append(deleted, id)
				return nil
			})
		assert.Empty(t, errs)
		assert.Equal(t, []string{"nothing"}, deleted, "its state is retired")
		assert.Empty(t, retired, "with nothing to delete")
		assert.Empty(t, u.Uploads)
	})

	t.Run("an upload whose listing fails is recorded", func(t *testing.T) {
		p := retireParams1924(t, e, "gs-unlisted-1924")
		p.bucket = "cargoship-test-1924-missing"
		states := &failedCycleStates{all: []resume.StateSummary{summary1924(p, "unlisted", old)}}
		u := tempList1924(t)
		var deleted []string
		retired, errs := retireCycleStates(context.Background(), cycleRun{p: p, completed: true}, states, u, now,
			func(id string) error {
				deleted = append(deleted, id)
				return nil
			})
		require.Len(t, errs, 1, "the listing's failure is named")
		assert.ErrorContains(t, errs[0], "NoSuchBucket")
		assert.Equal(t, []string{"unlisted"}, deleted)
		assert.Empty(t, retired, "no delete is advised for an upload no listing saw")
		require.Len(t, u.Uploads, 1, "it may have stored something, so it is recorded, and checked again later")
		assert.Equal(t, "cargoship-test-1924-missing", u.Uploads[0].Bucket)
	})
}
