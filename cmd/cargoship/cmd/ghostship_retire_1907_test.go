package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestIsFailedCycleStateOf pins which states a cycle retires (#1907): those
// of this writer's failed ghostship cycles of the same watch path, under the
// same bucket and prefix. A completed state, a sync's or an upload's, a
// cycle's of a cargoship before v0.52.0, which records no cycle, and another
// writer's or watch path's are left alone.
func TestIsFailedCycleStateOf(t *testing.T) {
	src := t.TempDir()
	p := syncRunParams{writerID: "w1", bucket: "b", prefix: "base/writers/w1", sourcePath: src}
	state := func(edit func(*resume.UploadState)) *resume.UploadState {
		s := &resume.UploadState{UploadID: "u", Bucket: "b", Prefix: "base/writers/w1", SourceDir: src,
			Settings: &resume.UploadSettings{Cycle: resume.CycleGhostship, WriterID: "w1"}}
		if edit != nil {
			edit(s)
		}
		return s
	}
	for _, c := range []struct {
		name string
		s    *resume.UploadState
		want bool
	}{
		{"a failed cycle of the watch path", state(nil), true},
		{"its prefix spelled with slashes", state(func(s *resume.UploadState) { s.Prefix = "/base/writers/w1/" }), true},
		{"its source spelled uncleaned", state(func(s *resume.UploadState) { s.SourceDir = src + string(filepath.Separator) + "." }), true},
		{"completed", state(func(s *resume.UploadState) { s.Completed = true }), false},
		{"a sync's", state(func(s *resume.UploadState) { s.Settings.Cycle = resume.CycleSync }), false},
		{"a cycle's before v0.52.0, or an upload's", state(func(s *resume.UploadState) { s.Settings.Cycle = "" }), false},
		{"no settings", state(func(s *resume.UploadState) { s.Settings = nil }), false},
		{"another writer's", state(func(s *resume.UploadState) { s.Settings.WriterID = "w2" }), false},
		{"another bucket's", state(func(s *resume.UploadState) { s.Bucket = "b2" }), false},
		{"another prefix's", state(func(s *resume.UploadState) { s.Prefix = "base/writers/w2" }), false},
		{"another watch path's", state(func(s *resume.UploadState) { s.SourceDir = t.TempDir() }), false},
		{"nil", nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, isFailedCycleStateOf(c.s, p))
		})
	}
}

// TestUnfinishedUploads_ForWriter pins what a heartbeat reports (#1907): the
// writer's own unfinished uploads, newest first, at most
// fleet.MaxUnfinishedUploads of them, and how many there are.
func TestUnfinishedUploads_ForWriter(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	u := &unfinishedUploads{}
	for i := range fleet.MaxUnfinishedUploads + 5 {
		u.Uploads = append(u.Uploads, unfinishedUpload{UploadID: fmt.Sprintf("w1-%03d", i), Bucket: "b", WriterID: "w1",
			RetiredAt: now.Add(time.Duration(i) * time.Minute)})
	}
	u.Uploads = append(u.Uploads, unfinishedUpload{UploadID: "w2-000", Bucket: "b", WriterID: "w2", RetiredAt: now.Add(time.Hour * 24)})

	ids, count := u.forWriter("w1")
	assert.Equal(t, fleet.MaxUnfinishedUploads+5, count, "all of the writer's are counted")
	require.Len(t, ids, fleet.MaxUnfinishedUploads, "the newest are named")
	assert.Equal(t, fmt.Sprintf("w1-%03d", fleet.MaxUnfinishedUploads+4), ids[0], "newest first")
	assert.Equal(t, "w1-005", ids[len(ids)-1])
	assert.NotContains(t, ids, "w2-000", "not another writer's")

	ids, count = u.forWriter("w3")
	assert.Empty(t, ids)
	assert.Zero(t, count)
}

// TestUnfinishedUploads_Saved pins that the list survives a restart (#1907):
// it is saved in the agent's state directory, once per upload. One that
// doesn't parse is moved aside, not overwritten, and the agent says so.
func TestUnfinishedUploads_Saved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ghostship", "unfinished-uploads.json")
	u, note, err := loadUnfinishedUploadsAt(path)
	require.NoError(t, err)
	assert.Empty(t, note)
	assert.Empty(t, u.Uploads, "no list yet")

	retired := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	a := unfinishedUpload{UploadID: "a", Bucket: "b", Prefix: "base/writers/w1", WriterID: "w1", Source: "/data", RetiredAt: retired}
	require.NoError(t, u.add(a, a))
	require.NoError(t, u.add(unfinishedUpload{UploadID: "a", Bucket: "b", Prefix: "/base/writers/w1/", WriterID: "w1"}))
	again, note, err := loadUnfinishedUploadsAt(path)
	require.NoError(t, err)
	assert.Empty(t, note)
	assert.Equal(t, []unfinishedUpload{a}, again.Uploads, "saved, once")

	require.NoError(t, os.WriteFile(path, []byte("{cargoship-test 1907"), 0o600))
	broken, note, err := loadUnfinishedUploadsAt(path)
	require.NoError(t, err)
	assert.Empty(t, broken.Uploads)
	assert.Contains(t, note, "doesn't parse")
	aside, err := filepath.Glob(path + ".unreadable-*")
	require.NoError(t, err)
	require.Len(t, aside, 1, "the list that doesn't parse is kept")
	assert.Contains(t, note, aside[0])
	data, err := os.ReadFile(aside[0])
	require.NoError(t, err)
	assert.Equal(t, "{cargoship-test 1907", string(data))

	memory := &unfinishedUploads{}
	require.NoError(t, memory.add(a), "a list that couldn't be loaded is kept in memory")
	assert.Equal(t, []unfinishedUpload{a}, memory.Uploads)
}
