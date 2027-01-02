package restore

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
)

// legacyJob saves a job in dir, a release's job directory before v0.47.0,
// as a release whose floor is mark saved it ("" for none, as every release
// before v0.58.0), and returns it and its file.
func legacyJob(t *testing.T, dir, mark string) (*Job, string) {
	t.Helper()
	s, err := NewStore(dir)
	require.NoError(t, err)
	job, err := s.NewJob("s3://b/p/uploads/u1", t.TempDir(), "us-east-1", "standard", 7, "b",
		[]string{"p/uploads/u1/shard-0/chunk-0.tar.zst"}, SelectionCriteria{FilePaths: []string{"a.txt"}}, 0.01,
		func(j *Job) { j.UploadID = "u1" })
	require.NoError(t, err)
	path := s.jobPath(job.ID)
	data, err := os.ReadFile(path) // #nosec G304 -- the test's own job file
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &fields))
	delete(fields, floor.Key)
	if mark != "" {
		fields[floor.Key] = json.RawMessage(`"` + mark + `"`)
	}
	data, err = json.Marshal(fields)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return job, path
}

// TestStrandedJobsWarning pins #3170's review, finding 4. A release before
// v0.47.0 saved restore jobs in $XDG_DATA_HOME/restore-jobs (#1245), and a
// release from v0.47.0 to v0.57.0 moved each into the job store. #3170
// removed the move, and the look for them with it, so such a job, whose
// Glacier retrieval may have been requested and billed, was passed over
// without a word, though DefaultStoreDir's comment said the floor refused
// each. The `restore jobs` commands warn of each now, in the floor's terms,
// with the way on once, and only of a restore job's file in that shared
// directory, as the move took one; nothing there is moved or written.
func TestStrandedJobsWarning(t *testing.T) {
	id := func(s string) string { return s }

	t.Run("none", func(t *testing.T) {
		t.Setenv("XDG_DATA_HOME", "")
		assert.Empty(t, StrandedJobsWarning(id), "no XDG_DATA_HOME, no directory to look in")
		xdg := t.TempDir()
		t.Setenv("XDG_DATA_HOME", xdg)
		assert.Empty(t, StrandedJobsWarning(id), "no directory")
		require.NoError(t, os.WriteFile(filepath.Join(xdg, "restore-jobs"), []byte("x"), 0o600))
		assert.Empty(t, StrandedJobsWarning(id), "a file, not ours")
	})

	t.Run("a job a release before v0.47.0 saved, among other files", func(t *testing.T) {
		xdg := t.TempDir()
		t.Setenv("XDG_DATA_HOME", xdg)
		legacy := filepath.Join(xdg, "restore-jobs")
		job, path := legacyJob(t, legacy, "")
		require.NoError(t, os.MkdirAll(filepath.Join(legacy, "sub.json"), 0o700))
		for name, body := range map[string]string{
			"notes.txt":             "x",
			"broken.json":           "{",
			"other-id.json":         `{"id":"not-this-name","s3_url":"s3://b/uploads/u"}`,
			"0123456789abcdef.json": `{"id":"0123456789abcdef","s3_url":"https://b/uploads/u"}`,
		} {
			require.NoError(t, os.WriteFile(filepath.Join(legacy, name), []byte(body), 0o600))
		}
		before := dirContents(t, legacy)

		got := StrandedJobsWarning(id)
		store, err := DefaultStoreDir()
		require.NoError(t, err)
		assert.Equal(t, legacy+" holds 1 restore job saved outside the job store, "+store+", which no command of "+
			"this release reads there. restore job "+job.ID+" at "+path+": "+floor.Message+"; "+jobWayOn, got)
		for _, name := range []string{"notes.txt", "broken.json", "other-id.json", "0123456789abcdef", "sub.json"} {
			assert.NotContains(t, got, name, "a file that isn't a restore job's isn't named")
		}
		assert.Equal(t, before, dirContents(t, legacy), "nothing there is moved or written")
		_, err = os.Stat(store)
		assert.ErrorIs(t, err, os.ErrNotExist, "nor is the job store made")
	})

	t.Run("two jobs, the way on once", func(t *testing.T) {
		xdg := t.TempDir()
		t.Setenv("XDG_DATA_HOME", xdg)
		legacy := filepath.Join(xdg, "restore-jobs")
		a, pa := legacyJob(t, legacy, "")
		b, pb := legacyJob(t, legacy, "")
		got := StrandedJobsWarning(id)
		assert.Contains(t, got, " holds 2 restore jobs saved outside the job store")
		assert.Contains(t, got, "restore job "+a.ID+" at "+pa+": "+floor.Message)
		assert.Contains(t, got, "restore job "+b.ID+" at "+pb+": "+floor.Message)
		assert.Contains(t, got, "For each one a release before "+floor.Release+" wrote: "+jobWayOn)
		floortest.AssertEachWayOnOnce(t, got, jobWayOn)
	})

	t.Run("a later release's, and one at this floor", func(t *testing.T) {
		for _, tc := range []struct {
			name, mark, want string
		}{
			{"a later release's", "v0.59", "upgrade cargoship to read it"},
			{"this release's, moved there by hand", floor.Mark, "is outside the job store; move it into the job store"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				xdg := t.TempDir()
				t.Setenv("XDG_DATA_HOME", xdg)
				job, path := legacyJob(t, filepath.Join(xdg, "restore-jobs"), tc.mark)
				got := StrandedJobsWarning(id)
				assert.Contains(t, got, "restore job "+job.ID+" at "+path)
				assert.Contains(t, got, tc.want)
				assert.NotContains(t, got, jobWayOn)
			})
		}
	})

	t.Run("each name as name shows it", func(t *testing.T) {
		xdg := t.TempDir()
		t.Setenv("XDG_DATA_HOME", xdg)
		legacyJob(t, filepath.Join(xdg, "restore-jobs"), "")
		got := StrandedJobsWarning(func(s string) string { return "<" + s + ">" })
		assert.True(t, strings.HasPrefix(got, "<"+filepath.Join(xdg, "restore-jobs")+"> holds"), got)
		assert.Contains(t, got, "<restore job ")
	})
}

// dirContents is each file's name and bytes in dir, and "dir" for a
// directory.
func dirContents(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	out := map[string]string{}
	for _, e := range entries {
		if e.IsDir() {
			out[e.Name()] = "dir"
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name())) // #nosec G304 -- the test's own files
		require.NoError(t, err)
		out[e.Name()] = string(data)
	}
	return out
}
