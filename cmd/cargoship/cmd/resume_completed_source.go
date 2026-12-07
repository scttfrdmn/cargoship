package cmd

import (
	"context"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/scttfrdmn/cargoship/pkg/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// sourceChange counts what changed in a source since an upload of it stored
// it: files new, changed and gone (#1786 review round 3).
type sourceChange struct{ added, changed, gone int }

// any reports whether anything changed.
func (c sourceChange) any() bool { return c.added+c.changed+c.gone > 0 }

// String says what changed, as "1 new, 0 changed and 0 gone".
func (c sourceChange) String() string {
	return fmt.Sprintf("%d new, %d changed and %d gone", c.added, c.changed, c.gone)
}

// changeSince compares the source at absPath with m, the files an upload of
// it stored, by size and modification time, as incremental planning and sync
// compare a file (manifest.FileChanged's rule). excludes are the upload's
// exclude patterns, which keep the files they match out of both. A file gone
// counts only with countGone.
func changeSince(m *manifest.Manifest, absPath string, excludes []string, countGone bool) (sourceChange, error) {
	tree, err := manifest.ScanLocalTree(absPath, excludes)
	if err != nil {
		return sourceChange{}, fmt.Errorf("scan %s: %w", absPath, err)
	}
	d, err := manifest.ComputeDelta(tree.Files, m, &manifest.SyncOptions{TrackDeletes: countGone})
	if err != nil {
		return sourceChange{}, fmt.Errorf("compare %s with upload %s: %w", absPath, m.UploadID, err)
	}
	return sourceChange{added: len(d.New), changed: len(d.Modified), gone: len(d.Deleted)}, nil
}

// completedChange returns what changed in the source at absPath since done's
// upload, which a resume found completed, stored it (#1786 review round 3).
// The upload's final manifest is read from store as a restore reads it. An
// incremental upload records only the files that changed in it, so the source
// is compared with the files of its whole chain, merged as restore merges
// them. A file gone isn't counted for one: `upload --incremental` records no
// file gone, so a new one would store nothing for it. state is the upload's
// local resume state, for its exclude patterns; nil without one.
func completedChange(ctx context.Context, store syncManifestStore, done *pipeline.CompletedUploadError,
	state *resume.UploadState, absPath string) (sourceChange, error) {
	encrypted := strings.HasPrefix(path.Base(done.Key), "manifest.encrypted.")
	m, _, err := store.readVersion(ctx, done.UploadID, encrypted)
	if err != nil {
		return sourceChange{}, fmt.Errorf("whether %s changed since upload %s completed can't be told: its final manifest "+
			"can't be read: %w", absPath, done.UploadID, err)
	}
	incremental := m.PreviousManifestID != ""
	if incremental {
		if m, err = manifest.ResolveEffective(ctx, m, store.fetcherFor(m)); err != nil {
			return sourceChange{}, fmt.Errorf("whether %s changed since upload %s completed can't be told: the versions it "+
				"builds on can't be read: %w", absPath, done.UploadID, err)
		}
	}
	var excludes []string
	if state != nil && state.Settings != nil {
		excludes = state.Settings.ExcludePatterns
	}
	change, err := changeSince(m, absPath, excludes, !incremental)
	if err != nil {
		return sourceChange{}, fmt.Errorf("whether %s changed since upload %s completed can't be told: %w", absPath,
			done.UploadID, err)
	}
	return change, nil
}

// settleCompleted settles a resume of state's upload that a resume found
// completed (done), for `upload --resume` and `create upload --resume` (#1786
// review round 3). While the source at absPath is unchanged since the upload
// stored it, there is nothing to do: it says so on out, as completedResume
// does, and returns true, and the state stays marked completed, so the same
// retry does nothing again. Once the source changed, the run is a new upload,
// as with no state: it removes the state (supersedeCompleted) and returns
// false. Doing nothing then left the change unstored, in silence, until
// `resume clean --completed`, so a retry or cron loop around --resume
// stopped backing up. A source that can't be compared is an error: neither
// is known to be right. `cargoship resume ID` names its upload, and starts no
// other, so it doesn't compare.
//
// #1786 review round 4: before it says there is nothing to do, it runs
// unchanged, when given: the checks that hold the run to the upload as it
// was stored (completedKept). A refusal from it is returned, and the
// state stays marked completed. A new upload, once the source changed, takes
// the run's own flags, so it doesn't run then.
func settleCompleted(ctx context.Context, out, warn io.Writer, store syncManifestStore, done *pipeline.CompletedUploadError,
	state *resume.UploadState, absPath string, unchanged func() error) (bool, error) {
	change, err := completedChange(ctx, store, done, state, absPath)
	if err != nil {
		return false, err
	}
	if change.any() {
		return false, supersedeCompleted(warn, done, absPath, change)
	}
	if unchanged != nil {
		if err := unchanged(); err != nil {
			return false, err
		}
	}
	reportCompleted(out, warn, done)
	_, _ = fmt.Fprintf(out, "   %s is unchanged since, so there is nothing to upload.\n", absPath)
	return true, nil
}

// completedKept holds an `upload --resume` of state's upload, which a resume
// found completed with its source unchanged since, to what the upload was
// stored with, as a resume of it is held (settleResume, keptOnResume), asked
// being the run's flags. It checks the key the upload was started with
// against security.require_encryption (requireStartedEncryption), and the
// encryption the flags ask for (resumeEncryption, #1786 review round 4). It
// also checks the storage class and the --tier-* settings, --auto-tier
// included (resumeStorageClass, resumeTierSettings, round 5). Each refuses
// with exit 2, in the words a resume of an unfinished upload gets.
//
// Round 3 checked none of them before it said there was nothing to upload. So
// `--kms-key-id K` on a completed plaintext upload, or `--storage-class
// GLACIER` on a STANDARD one, exited 0, and nothing said its data isn't under
// K or in GLACIER. Before round 3 the resume was refused for each. The flags
// that only shape how a run writes (the transfer mode, the shard count, the
// chunk flags) aren't checked: there is nothing to write, and they don't
// change what the completed upload holds for the user. answered is set when
// the user answered "yes" at the prompt, as for settleResume.
func completedKept(settings *config.FileSettings, state *resume.UploadState, asked resumeAsked, answered bool) error {
	err := requireStartedEncryption(settings, state, "upload", restartWithKey)
	if err == nil {
		_, _, err = resumeEncryption(state, asked.encryption)
	}
	if err == nil {
		_, err = resumeStorageClass(state, asked.storageClass, asked.changed("storage-class"), asked.autoTier)
	}
	if err == nil {
		_, err = resumeTierSettings(state, asked.tiers, asked.changed)
	}
	if err != nil && answered {
		return fmt.Errorf("%w. Answering no to the prompt starts a new upload instead", err)
	}
	return err
}

// completedSinceCheck is settleCompleted for an upload that completed after
// the resume's own check (refuseCompletedResume) and before the pipeline found
// it (done), as another run of it can complete it. The run is set up as the
// resume, not as a new upload, so a source changed since is an error that
// says to run the command again, which then finds the state marked completed
// and starts the new upload. Before, the run did nothing and succeeded
// (#1786 review round 3).
func completedSinceCheck(ctx context.Context, out, warn io.Writer, store syncManifestStore, done *pipeline.CompletedUploadError,
	state *resume.UploadState, absPath string) error {
	change, err := completedChange(ctx, store, done, state, absPath)
	if err != nil {
		return err
	}
	if change.any() {
		return fmt.Errorf("upload %s completed after this run checked it, and %s changed since (%s). Nothing was "+
			"uploaded; run the same command again, and it starts a new upload", done.UploadID, absPath, change)
	}
	reportCompleted(out, warn, done)
	_, _ = fmt.Fprintf(out, "   %s is unchanged since, so there is nothing to upload.\n", absPath)
	return nil
}

// supersedeCompleted removes the local resume state of done's upload, which
// a resume found completed while the source at absPath changed since (change),
// and says on warn that the run is a new upload, which supersedes it (#1786
// review round 3). The state would otherwise make every later --resume of the
// source find the upload completed again.
func supersedeCompleted(warn io.Writer, done *pipeline.CompletedUploadError, absPath string, change sourceChange) error {
	if err := resume.DeleteState(done.UploadID); err != nil {
		return fmt.Errorf("upload %s already completed, and %s changed since (%s), but its local resume state couldn't "+
			"be removed to start a new upload: %w. Run the command without --resume to start one", done.UploadID, absPath,
			change, err)
	}
	_, _ = fmt.Fprintf(warn, "--resume: upload %s already completed, and %s changed since (%s): starting a new upload. "+
		"The completed upload's local resume state is removed.\n", done.UploadID, absPath, change)
	return nil
}
