//go:build integration && unix

package cmd

import (
	"bytes"
	"context"
	"errors"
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

// resumeCmds1759 are the two commands that resume an interrupted `upload
// --incremental`, u, whose --prev-manifest file is prev.
var resumeCmds1759 = []struct {
	name string
	run  func(t *testing.T, e *uploadEmulator, u interruptedIncremental, prev string) (string, error)
}{
	{"cargoship resume", func(t *testing.T, _ *uploadEmulator, u interruptedIncremental, _ string) (string, error) {
		return runResumeCmd(t, u.id)
	}},
	{"upload --resume", func(t *testing.T, e *uploadEmulator, u interruptedIncremental, prev string) (string, error) {
		return e.upload(t, u.src, u.prefix, "--resume", "--incremental", "--prev-manifest", prev, "--direct-upload=false")
	}},
}

// interruptedIncrementalCmd stores two versions of a source under prefix,
// changes two chunks' worth of its files, and interrupts the real `upload
// --incremental` of them on the second version once its first chunk is
// stored. It returns the upload, and the --prev-manifest file it was given.
func interruptedIncrementalCmd(t *testing.T, e *uploadEmulator, prefix string) (interruptedIncremental, string) {
	t.Helper()
	v := newTwoVersions(t, e, prefix)
	rewriteVersion(t, v.src, "v3")
	prev := e.prevManifestFile(t, v.prefix, v.parent)
	id := e.interruptedUploadCmd(t, v.src, v.prefix, "--incremental", "--prev-manifest", prev, "--direct-upload=false")
	return interruptedIncremental{src: v.src, prefix: v.prefix, root: v.root, parent: v.parent, id: id}, prev
}

// TestResume_AnEncryptedVersionHoldsTheNumber pins #1759's review, item 3:
// the check that no other upload holds the version number a resume records
// read the destination's versions with the KMS client the resumed upload
// had, none unless it was started with --encrypt-manifest. An encrypted
// version 3 was a manifest it couldn't read, so `cargoship resume` recorded
// a second version 3, a plaintext one after an encrypted one.
func TestResume_AnEncryptedVersionHoldsTheNumber(t *testing.T) {
	ctx := context.Background()
	for i, c := range resumeCmds1759 {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t) // KMS: skips without the emulator
			u, prev := interruptedIncrementalCmd(t, e, fmt.Sprintf("resume-1759-encrypted-%d", i))
			// Another upload of the source on the same version, encrypted, is
			// version 3, the number the interrupted one has.
			_, err := e.upload(t, copySource(t, u.src), u.prefix, "--incremental", "--prev-manifest", prev,
				"--direct-upload=false", "--kms-key-id", e.newKey(t), "--encrypt-manifest", "--allow-mixed-roots")
			require.NoError(t, err)
			taken := e.newUploadID(t, u.prefix, u.root, u.parent, u.id)
			m, err := manifest.DownloadFromS3WithDecryption(ctx, e.s3, e.kms, e.bucket, u.prefix, taken)
			require.NoError(t, err)
			require.Equal(t, 3, m.VersionOrdinal)
			require.True(t, m.Encryption != nil && m.Encryption.ManifestEncrypted, "the other version 3 is encrypted")

			out, err := c.run(t, e, u, prev)
			require.Error(t, err, "a resume must not record a second version 3 after an encrypted one: %s", out)
			assert.NotContains(t, versionsUnder(t, e, u.prefix), u.id, "no version is recorded")
			if c.name == "upload --resume" {
				// upload's own check of the versions it follows (#1652) reads
				// them with a KMS client, and refuses a plaintext version after
				// an encrypted one before the number is checked.
				return
			}
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, taken)
		})
	}
}

// syncCycleState is an interrupted `cargoship sync` cycle: a version on
// v.parent, as sync's pipeline runs it, that records the files changed since
// it and one deleted.
func syncCycleState(t *testing.T, e *uploadEmulator, v twoVersions, set func(*pipeline.PipelineConfig)) string {
	t.Helper()
	changed := rewriteVersion(t, v.src, "v3")
	gone := fmt.Sprintf("f%04d.dat", interruptedFiles-1)
	require.NoError(t, os.Remove(filepath.Join(v.src, gone)))
	id := fmt.Sprintf("20261206-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, v.src, v.prefix, id, func(cfg *pipeline.PipelineConfig) {
		cfg.SyncType, cfg.PreviousUploadID = manifest.SyncTypeIncremental, v.parent
		cfg.IncludeOnlyFiles, cfg.DeletedPaths = changed, []string{gone}
		cfg.DatasetID, cfg.VersionOrdinal = v.datasetID, 3
		if set != nil {
			set(cfg)
		}
	})
	return id
}

// cycleKinds1759 are the cycles a resume tells apart (#1759 review rounds 2
// and 3), as each command's pipeline records them: `cargoship sync`'s and a
// ghostship agent's, both with no deletions, so the record alone tells them
// from an upload's; and one saved before the cycle was recorded, which only
// its deletions tell from an upload's, and not from each other. started is
// what the warning that there is no snapshot says, remedy what a refusal
// says to do, and not what it mustn't say.
var cycleKinds1759 = []struct {
	name                 string
	set                  func(*pipeline.PipelineConfig)
	started, remedy, not string
}{
	{"cargoship sync", func(cfg *pipeline.PipelineConfig) {
		cfg.SyncCycle, cfg.DeletedPaths = newSyncPipelineConfig(syncPipelineParams{}).SyncCycle, nil
	}, "was started by `cargoship sync`, which saves no snapshot of the version it builds on",
		"Run the same `cargoship sync` again", "ghostship"},
	{"a ghostship agent", func(cfg *pipeline.PipelineConfig) {
		g := newSyncPipelineConfig(ghostshipPipelineParams(syncRunParams{}, nil, "", "", nil, "", 0))
		cfg.SyncCycle, cfg.DeletedPaths = g.SyncCycle, nil
	}, "was started by a `cargoship ghostship run` cycle, which saves no snapshot of the version it builds on",
		"`cargoship ghostship run`", "Run the same `cargoship sync` again"},
	{"saved before the cycle was recorded", nil,
		"was started by `cargoship sync` or a `cargoship ghostship run` cycle, which saves no snapshot of the version it builds on",
		"`cargoship ghostship run`", ""},
}

// TestResume_ASyncCycle pins #1759's review, item 4: `cargoship resume` of an
// interrupted sync cycle blamed its missing snapshot of the version it builds
// on on "a state saved before v0.52.0", though sync saves none, and a refusal
// told the user to upload the source again with `cargoship upload
// --incremental`, which records none of the files the sync found deleted, so
// a restore would bring them back. It names the sync now, and the way on:
// the same sync, run again. Round 3, item 4: a ghostship agent's cycle was
// told to run `cargoship sync`; it names the agent now, and a state that
// can't tell the two apart names both.
func TestResume_ASyncCycle(t *testing.T) {
	for i, k := range cycleKinds1759 {
		t.Run(k.name+"/a parent that is there", func(t *testing.T) {
			e := newUploadEmulator(t)
			v := newTwoVersions(t, e, fmt.Sprintf("resume-1759-sync-ok-%d", i))
			id := syncCycleState(t, e, v, k.set)
			out, err := runResumeCmd(t, id)
			require.NoError(t, err, out)
			assert.Contains(t, out, k.started)
			assert.NotContains(t, out, "a state saved before v0.52.0")
		})
		t.Run(k.name+"/the parent deleted before the resume", func(t *testing.T) {
			e := newUploadEmulator(t)
			v := newTwoVersions(t, e, fmt.Sprintf("resume-1759-sync-gone-%d", i))
			id := syncCycleState(t, e, v, k.set)
			e.deleteKeys(t, e.keys(t, v.prefix+"/uploads/"+v.parent)...)
			out, err := runResumeCmd(t, id)
			require.Error(t, err, out)
			var changed *parentChangedError
			assert.True(t, errors.As(err, &changed), "%v", err)
			assert.ErrorContains(t, err, k.remedy)
			assert.NotContains(t, err.Error(), "cargoship upload --incremental", "an upload records none of the cycle's deletions")
			if k.not != "" {
				assert.NotContains(t, err.Error(), k.not)
			}
		})
	}
}

// TestResumedParent_SavesTheSnapshotItTakes pins #1759's review, item 6: a
// resume of an upload whose state records no snapshot of the version it
// builds on took one, and didn't save it. A resume interrupted again then
// started with none, and missed a change made between the two resumes.
func TestResumedParent_SavesTheSnapshotItTakes(t *testing.T) {
	ctx := context.Background()
	e := newUploadEmulator(t)
	u := newInterruptedIncremental(t, e, "resume-1759-snapshot")
	state, err := resume.LoadState(u.id)
	require.NoError(t, err)
	none, err := resume.LoadParentSnapshot(u.id)
	require.NoError(t, err)
	require.Nil(t, none, "a state saved as before #1625 recorded the snapshot")

	var warn bytes.Buffer
	p, err := resumedParent(ctx, &warn, e.s3, nil, state, nil)
	require.NoError(t, err)
	require.NotNil(t, p)
	require.Contains(t, warn.String(), "records no snapshot of the version it builds on")
	snap, err := resume.LoadParentSnapshot(u.id)
	require.NoError(t, err)
	require.NotNil(t, snap, "the snapshot the resume took is saved")
	assert.Equal(t, u.parent, snap.UploadID)
	assert.Equal(t, p.objects, snap.Objects)

	// The resume is interrupted, and a prune rewrites the version before the
	// next one.
	require.NoError(t, parentChanges[2].act(t, e, u.prefix, u.parent)())
	warn.Reset()
	_, err = resumedParent(ctx, &warn, e.s3, nil, state, nil)
	require.Error(t, err, "the next resume compares the version with the snapshot the first one took")
	assert.ErrorContains(t, err, "rewritten")
	assert.NotContains(t, warn.String(), "records no snapshot")
}

// The tests below pin #1759's review, item 5: `upload --resume` runs the
// checks `cargoship resume` runs (resumeChecks), and with that call replaced
// by nothing only two of the snapshot tests failed. These fail then.

// TestUploadResume_RefusesATakenVersionNumber: another upload took the
// version number before the resume.
func TestUploadResume_RefusesATakenVersionNumber(t *testing.T) {
	e := newUploadEmulator(t)
	u, prev := interruptedIncrementalCmd(t, e, "resume-1759-taken")
	_, err := e.upload(t, copySource(t, u.src), u.prefix, "--incremental", "--prev-manifest", prev, "--direct-upload=false",
		"--allow-mixed-roots")
	require.NoError(t, err)
	taken := e.newUploadID(t, u.prefix, u.root, u.parent, u.id)
	before := e.keys(t, u.prefix+"/uploads/"+u.id)

	out, err := resumeCmds1759[1].run(t, e, u, prev)
	require.Error(t, err, "a resume must not record a second version 3, a fork: %s", out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, taken)
	assert.NotContains(t, versionsUnder(t, e, u.prefix), u.id, "no version is recorded")
	assert.ElementsMatch(t, before, e.keys(t, u.prefix+"/uploads/"+u.id), "nothing is uploaded or deleted")
	assert.True(t, resume.StateExists(u.id), "#1795 review round 2: a refusal before anything is written keeps the local state")
}

// TestUploadResume_ChecksTheVersionNumberAgainBeforeTheManifest: another
// upload took it while the resume ran.
func TestUploadResume_ChecksTheVersionNumberAgainBeforeTheManifest(t *testing.T) {
	ctx := context.Background()
	e := newUploadEmulator(t)
	u, prev := interruptedIncrementalCmd(t, e, "resume-1759-taken-late")
	taken := fmt.Sprintf("20261206-%016x", time.Now().UnixNano())
	race := newParentRace(t, e, firstDataWrite(u.prefix, u.root, u.parent), func() error {
		m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, u.prefix, u.parent)
		if err != nil {
			return err
		}
		m.UploadID, m.VersionOrdinal, m.PreviousManifestID = taken, 3, u.parent
		return m.UploadToS3(ctx, e.s3, true)
	})
	endpointFor1625(t, race.url)

	out, err := resumeCmds1759[1].run(t, e, u, prev)
	require.True(t, race.fired, "the resume never stored a data object: %v\n%s", err, out)
	require.NoError(t, race.actErr)
	require.Error(t, err, "a resume must not record a second version 3, a fork: %s", out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, taken)
	assert.NotContains(t, versionsUnder(t, e, u.prefix), u.id, "no version is recorded")
	assert.False(t, resume.StateExists(u.id), "it can't be resumed, so the local state is removed")
}

// TestUploadResume_ChecksTheVersionItBuildsOnWhileItRuns: the version it
// builds on changes while the resume runs.
func TestUploadResume_ChecksTheVersionItBuildsOnWhileItRuns(t *testing.T) {
	for i, c := range parentChanges {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			u, prev := interruptedIncrementalCmd(t, e, fmt.Sprintf("resume-1759-race-%d", i))
			race := newParentRace(t, e, firstDataWrite(u.prefix, u.root, u.parent), c.act(t, e, u.prefix, u.parent))
			endpointFor1625(t, race.url)

			out, err := resumeCmds1759[1].run(t, e, u, prev)
			require.True(t, race.fired, "the resume never stored a data object: %v\n%s", err, out)
			require.NoError(t, race.actErr)
			require.Error(t, err, "a resume whose parent changed while it ran must not record a version on it: %s", out)
			var changed *parentChangedError
			assert.True(t, errors.As(err, &changed), "%v", err)
			assert.ErrorContains(t, err, u.parent)
			assertResumeWording(t, err, u.id)
			assertNoNewVersion(t, e, u.prefix, u.root, u.parent)
			assert.False(t, resume.StateExists(u.id), "nothing is left to resume, so the local state is removed")
		})
	}
}

// TestUploadResume_KeepsAnUploadWhoseParentCouldntBeChecked: the check just
// before the manifest is written couldn't list the version (503 SlowDown).
func TestUploadResume_KeepsAnUploadWhoseParentCouldntBeChecked(t *testing.T) {
	ctx := context.Background()
	e := newUploadEmulator(t)
	u, prev := interruptedIncrementalCmd(t, e, "resume-1759-503")
	before := e.keys(t, u.prefix+"/uploads/"+u.id)
	proxyURL, failed := parentListsFailAfterData(t, e, u)
	endpointFor1625(t, proxyURL)

	out, err := resumeCmds1759[1].run(t, e, u, prev)
	require.Positive(t, failed.Load(), "the parent was never listed again after the data: %v\n%s", err, out)
	require.Error(t, err, "a resume whose parent couldn't be checked must not record a version: %s", out)
	assert.ErrorContains(t, err, "couldn't be checked")
	assert.ErrorContains(t, err, "SlowDown")
	assert.ErrorContains(t, err, "run the same command with --resume again", "it names the command that tries again")
	assert.NotContains(t, versionsUnder(t, e, u.prefix), u.id, "no version is recorded")
	assert.Subset(t, e.keys(t, u.prefix+"/uploads/"+u.id), before, "what the earlier runs stored is kept")
	require.True(t, resume.StateExists(u.id), "the local state is kept, so the upload can be resumed")

	endpointFor1625(t, substrateURL)
	out, err = resumeCmds1759[1].run(t, e, u, prev)
	require.NoError(t, err, "once the bucket answers, the upload resumes: %s", out)
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, u.prefix, u.id)
	require.NoError(t, err)
	assert.Equal(t, u.parent, m.PreviousManifestID)
}
