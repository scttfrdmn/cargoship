package manifest

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// guardPrevious is a previous version holding n files, the first split in
// two parts so the guard is seen to count paths, not entries.
func guardPrevious(n int) *Manifest {
	m := &Manifest{UploadID: "u1"}
	for i := 0; i < n; i++ {
		m.Files = append(m.Files, FileEntry{Path: fmt.Sprintf("/src/f%d", i), S3Key: "k", ObjectETag: "e", Mode: new(uint32(0o644))})
	}
	if n > 0 {
		m.Files = append(m.Files, FileEntry{Path: "/src/f0", PartIndex: 1, S3Key: "k", ObjectETag: "e", Mode: new(uint32(0o644))})
	}
	return m
}

func guardDelta(deleted int) *DeltaResult {
	d := &DeltaResult{}
	for i := 0; i < deleted; i++ {
		d.Deleted = append(d.Deleted, fmt.Sprintf("/src/f%d", i))
	}
	return d
}

// TestDeletionGuard pins #1450: an empty source and a mass deletion are
// refused unless the caller opts in.
func TestDeletionGuard(t *testing.T) {
	tests := []struct {
		name      string
		guard     DeletionGuard
		scanned   int
		previous  *Manifest
		deleted   int
		wantEmpty bool
		wantCap   bool
	}{
		{name: "empty first sync", scanned: 0, wantEmpty: true},
		{name: "empty first sync allowed", guard: DeletionGuard{AllowEmptySource: true}, scanned: 0},
		{name: "empty after files", scanned: 0, previous: guardPrevious(4), deleted: 4, wantEmpty: true},
		{name: "empty after files, not tracking deletes", scanned: 0, previous: guardPrevious(4), wantEmpty: true},
		{name: "empty after files allowed, cap not applied", guard: DeletionGuard{AllowEmptySource: true},
			scanned: 0, previous: guardPrevious(4), deleted: 4},
		{name: "empty after an empty version", scanned: 0, previous: guardPrevious(0), wantEmpty: true},
		{name: "half deleted is at the default cap", scanned: 2, previous: guardPrevious(4), deleted: 2},
		{name: "over the default cap", scanned: 1, previous: guardPrevious(4), deleted: 3, wantCap: true},
		{name: "raised cap", guard: DeletionGuard{MaxDeletePercent: 75}, scanned: 1, previous: guardPrevious(4), deleted: 3},
		{name: "lowered cap", guard: DeletionGuard{MaxDeletePercent: 10}, scanned: 3, previous: guardPrevious(4), deleted: 1, wantCap: true},
		{name: "cap off", guard: DeletionGuard{MaxDeletePercent: 100}, scanned: 1, previous: guardPrevious(4), deleted: 4},
		{name: "no previous version", scanned: 3},
		{name: "nothing deleted", scanned: 4, previous: guardPrevious(4)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.guard.Check("/src", tt.scanned, tt.previous, guardDelta(tt.deleted))
			var empty *EmptySourceError
			var capErr *DeletionCapError
			assert.Equal(t, tt.wantEmpty, errors.As(err, &empty), "EmptySourceError: %v", err)
			assert.Equal(t, tt.wantCap, errors.As(err, &capErr), "DeletionCapError: %v", err)
			if !tt.wantEmpty && !tt.wantCap {
				assert.NoError(t, err)
			}
		})
	}
}

func TestDeletionGuard_Messages(t *testing.T) {
	err := DeletionGuard{}.Check("/mnt/share", 0, nil, &DeltaResult{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "/mnt/share holds no files, so there is nothing to back up")
	assert.Contains(t, err.Error(), "pass --allow-empty-source")

	err = DeletionGuard{}.Check("/mnt/share", 0, guardPrevious(2), guardDelta(2))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "upload u1) holds 2")
	assert.Contains(t, err.Error(), "pass --allow-empty-source")

	err = DeletionGuard{MaxDeleteOptIn: "max_delete_percent on this watch path"}.
		Check("/mnt/share", 1, guardPrevious(4), guardDelta(3))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "3 of the 4 files in the previous version of /mnt/share deleted (75%, over the 50% cap)")
	assert.Contains(t, err.Error(), "max_delete_percent on this watch path")

	err = DeletionGuard{EmptySourceOptIn: "allow_empty_source: true"}.Check("/mnt/share", 0, nil, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "allow_empty_source: true")
}

// TestDeletionGuard_CheckFull pins #1639: a full version that takes the place
// of a dataset's newest version is refused when it would leave out more of
// that dataset's files than the cap allows, counted as a version's deletions
// are.
func TestDeletionGuard_CheckFull(t *testing.T) {
	scan := func(names ...string) []FileInfo {
		var fs []FileInfo
		for _, n := range names {
			fs = append(fs, FileInfo{Path: n})
		}
		return fs
	}
	replaced := guardPrevious(4) // /src/f0 (two parts) to /src/f3
	replaced.SourcePath = "/src"
	tests := []struct {
		name      string
		guard     DeletionGuard
		local     []FileInfo
		replaced  *Manifest
		wantEmpty bool
		wantLeft  int // > 0: a *DeletionCapError leaving out this many
	}{
		{name: "first sync", local: scan("f0")},
		{name: "empty first sync", wantEmpty: true},
		{name: "every file found", local: scan("f0", "f1", "f2", "f3", "new"), replaced: replaced},
		{name: "half left out is at the cap", local: scan("f0", "f1"), replaced: replaced},
		{name: "a split file is one file", local: scan("f1"), replaced: replaced, wantLeft: 3},
		{name: "directories aren't files", local: append(scan("f0"), FileInfo{Path: "f1", IsDir: true}),
			replaced: replaced, wantLeft: 3},
		{name: "cap off", guard: DeletionGuard{MaxDeletePercent: 100}, local: scan("f0"), replaced: replaced},
		{name: "empty source", local: nil, replaced: replaced, wantEmpty: true},
		{name: "an identity with no file list", local: scan("f0"), replaced: &Manifest{UploadID: "u1", DatasetID: "d"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.guard.CheckFull("/src", tt.local, tt.replaced)
			var empty *EmptySourceError
			var capErr *DeletionCapError
			assert.Equal(t, tt.wantEmpty, errors.As(err, &empty), "EmptySourceError: %v", err)
			if assert.Equal(t, tt.wantLeft > 0, errors.As(err, &capErr), "DeletionCapError: %v", err) && capErr != nil {
				assert.Equal(t, tt.wantLeft, capErr.Deleted)
				assert.Equal(t, 4, capErr.PreviousFiles)
				assert.True(t, capErr.Full)
				assert.Equal(t, "u1", capErr.PreviousUploadID)
				assert.Contains(t, err.Error(), "refusing to upload a full version of /src without 3 of the 4 files of "+
					"the version it replaces (upload u1; 75%, over the 50% cap)")
				assert.Contains(t, err.Error(), "--max-delete-percent")
			}
			if !tt.wantEmpty && tt.wantLeft == 0 {
				assert.NoError(t, err)
			}
		})
	}
}
