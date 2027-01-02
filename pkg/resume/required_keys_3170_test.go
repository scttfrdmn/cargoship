package resume

import (
	"errors"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/jsonkeys/jsonkeystest"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// fullState is a state of upload id that records a value of every nested
// struct its type has, so each key every state records is present at every
// depth: its settings, their DVC pipeline and tier, and a shard with a
// multipart upload.
func fullState(id string) *UploadState {
	yes := true
	return &UploadState{UploadID: id, StartTime: time.Now(), SourceDir: "/data", Bucket: "b", Prefix: "p",
		EncryptManifest: true, TotalFiles: 2, TotalBytes: 20, CompletedFiles: 1, CompletedBytes: 10,
		Settings: &UploadSettings{FileChecksums: true, FrameSize: MinFrameSize, PreviousUploadID: "parent",
			Cycle: CycleSync, TrackDeletes: &yes, DeletedPaths: []string{"gone.txt"},
			DVCPipeline: &manifest.DVCPipeline{StageName: "train", Deps: []manifest.DVCDep{{Path: "in"}},
				Outputs: []manifest.DVCOut{{Path: "out"}}},
			Tier: &TierSettings{HotDays: 30, ColdDays: 90, ArchiveDays: 365, FallbackToMtime: true}},
		Shards: []ShardState{{ShardID: 0, CompletedFiles: 1, CompletedBytes: 10,
			MultipartUploads: []MultipartState{{S3Key: "p/uploads/u/shard-0/chunk-0.tar.zst", UploadID: "mpu"}}}},
	}
}

// TestLoadState_RefusesAStateWithoutAnyKeyItAlwaysRecords pins #3170's
// review, finding 1: the required-field check judged decoded values, so a
// state without file_checksums, frame_size or encrypt_manifest resumed as
// false or 0, as a plaintext manifest, with no frame index. Every key a
// state records because its field's tag has no omitempty is required now,
// as the type says (jsonkeys.Missing): LoadState and the summary's read
// refuse a state without any one of them, naming it, at every depth. A
// field added later without omitempty is checked too, or this fails until
// fullState records it.
func TestLoadState_RefusesAStateWithoutAnyKeyItAlwaysRecords(t *testing.T) {
	id := fmt.Sprintf("required-keys-3170-%x", time.Now().UnixNano())
	t.Cleanup(func() { _ = RemoveStateAsAsked(id, io.Discard) })
	require.NoError(t, SaveState(fullState(id)))
	dir, err := GetStateDir()
	require.NoError(t, err)
	path, err := statePath(dir, id)
	require.NoError(t, err)
	doc, err := os.ReadFile(path) // #nosec G304 -- the test's own state file
	require.NoError(t, err)

	incomplete := func(err error) bool { return errors.Is(err, ErrIncomplete) }
	floorFirst := jsonkeystest.Elsewhere{Key: floor.Key, Refused: func(err error) bool {
		return errors.Is(err, floor.ErrBelow)
	}}
	for name, load := range map[string]func() error{
		"LoadState":        func() error { _, err := LoadState(id); return err },
		"LoadStateSummary": func() error { _, err := LoadStateSummary(id); return err },
	} {
		t.Run(name, func(t *testing.T) {
			jsonkeystest.EachRequiredKeyRefused(t, doc, &UploadState{}, func(data []byte) error {
				if err := os.WriteFile(path, data, 0o600); err != nil {
					return err
				}
				return load()
			}, incomplete, floorFirst)
		})
	}
}

// TestLoadParentSnapshot_TakesASnapshotWithoutAnyKeyItAlwaysRecordsForIncomplete
// pins #3170's review, finding 1, for the parent snapshot beside a state:
// one without a key every snapshot records is incomplete (ErrIncomplete,
// naming the key), which a resume takes anew, with a warning, as one it
// can't read (finding 2).
func TestLoadParentSnapshot_TakesASnapshotWithoutAnyKeyItAlwaysRecordsForIncomplete(t *testing.T) {
	id := fmt.Sprintf("required-keys-snap-3170-%x", time.Now().UnixNano())
	t.Cleanup(func() { _ = RemoveStateAsAsked(id, io.Discard) })
	require.NoError(t, SaveParentSnapshot(id, &ParentSnapshot{UploadID: id,
		Objects: map[string]string{"p/uploads/u/manifest.json": `"etag"`}}))
	dir, err := GetStateDir()
	require.NoError(t, err)
	path, err := parentSnapshotPath(dir, id)
	require.NoError(t, err)
	doc, err := os.ReadFile(path) // #nosec G304 -- the test's own snapshot
	require.NoError(t, err)

	jsonkeystest.EachRequiredKeyRefused(t, doc, &ParentSnapshot{}, func(data []byte) error {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			return err
		}
		_, err := LoadParentSnapshot(id)
		return err
	}, func(err error) bool { return errors.Is(err, ErrIncomplete) && floor.WayOn(err) == "" },
		jsonkeystest.Elsewhere{Key: floor.Key, Refused: func(err error) bool { return errors.Is(err, floor.ErrBelow) }})
}
