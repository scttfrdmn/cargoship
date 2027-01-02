//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResumedParent_ReplacesASnapshotThatCantBeUsed pins #3170 review, round
// 4, rule C: the parent snapshot is a cache of the version an upload builds
// on, and one this release saved that lacks a key every snapshot records
// (its own older form) is replaced by the fresh one a resume takes, with a
// note. Round 3 kept it: the resume took a snapshot anew and couldn't save
// it, every resume after it did the same, and `resume clean --completed`
// kept the completed upload's state, beside the snapshot, for good.
func TestResumedParent_ReplacesASnapshotThatCantBeUsed(t *testing.T) {
	const id = "20270102-3170317031703170"
	e := newUploadEmulator(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("resume-parent-replaced-3170-%d", time.Now().UnixNano())
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3170 a\n", "b.txt": "cargoship-test 3170 b\n"})
	parent := e.uploadedIDWith(t, src, prefix)

	var warn bytes.Buffer
	p, err := incrementalParent(ctx, &warn, e.s3, e.bucket, prefix, parent, parentRole{})
	require.NoError(t, err, warn.String())
	require.NotNil(t, p, warn.String())
	local, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, parent)
	require.NoError(t, err)
	store := syncManifestStore{s3: e.s3, bucket: e.bucket, prefix: prefix}
	require.NoError(t, checkIncrementalParentData(ctx, &warn, p, parentRole{}, local, storedVersion(store, parent, false)),
		warn.String())
	saveParentSnapshot(&warn, id, p, "")
	t.Cleanup(func() { _ = os.Remove(filepath.Join(stateDir3170(t), id+resume.ParentSnapshotExtension)) })
	mixed := false
	state := &resume.UploadState{UploadID: id, Bucket: e.bucket, Prefix: prefix, StartTime: time.Now(), TotalFiles: 1,
		Settings: &resume.UploadSettings{PreviousUploadID: parent, AllowMixedRoots: &mixed}}
	require.NoError(t, resume.SaveState(state))
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })

	// The snapshot, as this release's own older form: without "objects".
	path := filepath.Join(stateDir3170(t), id+resume.ParentSnapshotExtension)
	data, err := os.ReadFile(path) // #nosec G304 -- the test's own file
	require.NoError(t, err)
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &raw))
	delete(raw, "objects")
	data, err = json.Marshal(raw)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	_, err = resume.LoadParentSnapshot(id)
	require.ErrorIs(t, err, resume.ErrIncomplete, "the snapshot can't be used")

	warn.Reset()
	got, err := resumedParent(ctx, &warn, e.s3, nil, state, nil)
	require.NoError(t, err, warn.String())
	require.NotNil(t, got, warn.String())
	note := "replaced the parent snapshot of upload " + id + ", " + path + ", which was this release's own older form: "
	assert.Equal(t, 1, bytes.Count(warn.Bytes(), []byte(note)), "it says it replaced it, once:\n%s", warn.String())
	assert.Contains(t, warn.String(), "with this resume's snapshot of")
	again, err := resume.LoadParentSnapshot(id)
	require.NoError(t, err, "the snapshot is replaced by the fresh one:\n%s", warn.String())
	require.NotNil(t, again)
	assert.True(t, again.TakenByResume)
	assert.NotEmpty(t, again.Objects, "which records the version's objects")

	// The upload completes, and the clean of its state removes it, and
	// the snapshot with it.
	state.CompletedFiles, state.Completed = 1, true
	require.NoError(t, resume.SaveState(state))
	out, err := runResumeClean(t, "--completed")
	require.NoError(t, err, out)
	assert.False(t, resume.StateExists(id), "the completed upload's state is removed:\n%s", out)
	assert.NoFileExists(t, path, "and its snapshot")
}

// stateDir3170 is the resume state directory.
func stateDir3170(t *testing.T) string {
	t.Helper()
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	return dir
}
