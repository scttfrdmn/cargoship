package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// NewResumeCmd creates the 'resume' command for managing resumable uploads
func NewResumeCmd() *cobra.Command {
	var ignoreBudget bool // #991
	// #2620: the trust the version an incremental upload builds on needs,
	// given again, as upload --resume takes it (prevFile). An interrupted
	// sync run with either said to run `cargoship resume`, which refused.
	var trustPlaintext bool
	var trustKeys manifestKeys
	cmd := &cobra.Command{
		Use:   "resume [upload-id]",
		Short: "Manage resumable uploads",
		Long: `Manage resumable uploads including listing, resuming, and cleaning up old states.

The resume command allows you to:
- List all resumable uploads with their progress
- Resume a specific interrupted upload by ID
- Clean up old state files to free disk space

Examples:
  # List all resumable uploads
  cargoship resume list

  # Resume a specific upload
  cargoship resume 20261201-a1b2c3d4e5f60718

  # Clean up state files older than 24 hours
  cargoship resume clean --older-than 24h

  # Clean up all completed uploads
  cargoship resume clean --completed

State files are stored in ~/.cargoship/state/
Each state file contains upload progress, configuration, and file hashes.
`,
		// resume's own argument is an upload ID, so an argument that names no
		// subcommand isn't an unknown command (#1461's group check).
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return cmd.Help()
			}

			// Direct resume by upload ID
			uploadID := args[0]
			// #2319: a usage error, before it says anything, as resume clean
			// refuses it. It said it was resuming the upload, then exited 1.
			if err := resume.ValidateUploadID(uploadID); err != nil {
				return fmt.Errorf("%w: %w ('cargoship resume list' lists the uploads it can resume)", ErrUsage, err)
			}
			// #2217: a budget in the config file refuses the resume (#1694)
			// before it says anything. The refusal came at the gate, after
			// the upload's state was printed. The gate keeps its own check.
			if err := refuseFilePolicies(userSettings(), "resume"); err != nil { // #2318: --ignore-budget too
				return err
			}
			if !ignoreBudget {
				if err := refuseFileBudgets(userSettings(), "resume"); err != nil {
					return err
				}
			}
			termsafe.Printf("🔄 Resuming upload: %s\n\n", uploadID)

			// Load state
			state, err := resume.LoadState(uploadID)
			if err != nil {
				return loadStateError(uploadID, err)
			}
			if err := resumeTrustApplies(cmd, state); err != nil {
				return err
			}

			// Display upload info
			displayUploadInfo(state)

			if state.IsComplete() {
				termsafe.Println("\n✅ This upload already completed — nothing to resume.")
				return nil
			}
			if err := refuseNonCanonicalState(state); err != nil { // #3167: before any write
				return err
			}
			if err := refuseBucketless(state); err != nil { // #3018 review, round 5: before its gate
				return err
			}
			// #2318 review round 3: the class the upload started in, which
			// the resume stores the rest in. refuseFilePolicies, above, comes
			// before the state that records it is loaded.
			if err := refuseOldDefaultClass(userSettings(), "resume", state.StorageClass); err != nil {
				return err
			}
			if err := keepResumedState(cmd.ErrOrStderr(), state); err != nil {
				return err
			}

			// #1459: security.require_encryption, which upload and sync enforce
			// (#989), was ignored here, so an upload started without a key was
			// finished without one.
			if err := requireResumeEncryption(userSettings(), state); err != nil {
				return err
			}

			// #991: the pre-write cap gate upload has (#629), on what is left to
			// upload, against the upload's own project. resume had none.
			ctx := context.Background()
			projectID := ""
			var tags map[string]string // its --tag values, which its record carries
			if state.Settings != nil {
				projectID, tags = state.Settings.ProjectID, state.Settings.Tags
			}
			var costMgr *cost.Manager
			var budgetHold *cost.BudgetHold // #2880: the gate's reservation, if it made one
			gate := newGateContext(ctx)     // #2754 review, round 3
			defer gate.stop()
			if !ignoreBudget {
				if costMgr, err = loadBudgetGate(gate.ctx, cmd.ErrOrStderr(), "resume"); err != nil {
					return err
				}
				if costMgr != nil {
					hold, err := enforceBudgetCaps(ctx, cmd.ErrOrStderr(), costMgr, projectID, cargoconfig.StorageClass(state.StorageClass), state.Region,
						resumeGateLoad(ctx, state))
					if err != nil {
						return err
					}
					budgetHold = hold
					defer endBudgetHold(cmd.ErrOrStderr(), hold) // #2880: released after the record, or left for a resume
				}
			}

			// Rebuild the S3 client and pipeline from the saved state, in resume
			// mode: the pipeline downloads the S3 partial manifest for this upload
			// ID and skips every chunk already uploaded, transferring only the rest.
			httpConfig := cargoconfig.DefaultHTTPTransportConfig()
			s3Client, err := cargoconfig.GetOrCreateS3Client(ctx, state.Bucket, state.Region, fileProfile(userSettings()), httpConfig) // #989
			if err != nil {
				return fmt.Errorf("failed to create S3 client: %w", err)
			}

			// #913: an --encrypt-manifest upload resumes encrypted, which needs KMS.
			// #1625 review: and the destination's versions are read with KMS
			// whatever the upload is, since an encrypted one may hold its
			// version number (building the client makes no request).
			if state.EncryptManifest && state.KMSKeyID == "" {
				return fmt.Errorf("upload %s was started with --encrypt-manifest but its saved state has no KMS key", state.UploadID)
			}
			awsCfg, err := loadAWSConfig(ctx, state.Region, state.Bucket)
			if err != nil {
				return fmt.Errorf("failed to load AWS config for KMS: %w", err)
			}
			readKMS := newKMSClient(awsCfg, s3Client, state.Bucket)
			var kmsClient *kms.Client
			if state.EncryptManifest {
				kmsClient = readKMS
			}

			// #1625: an interrupted `upload --incremental` builds on another
			// version, checked as upload checks it (#1562): now, against the
			// version as it was when the upload started, and again just before
			// the manifest is written. resume checked neither, so it recorded a
			// version chained to one that was gone. Nor may another version
			// have taken its number since.
			// #1740: and the version chain it builds on is judged, as upload
			// --resume judges its --prev-manifest's (#1652).
			// #2620 review: each `cargoship resume` this one names repeats the
			// trust flags it was given; without them, that command refuses the
			// version they trust.
			trusted := prevFile{trust: trustPlaintext, trustKeys: trustKeys}
			flags := resumeTrust(state, trusted)
			way := incrementalWay{resumed: state.UploadID, by: resumeByCommand, flags: flags}
			role := parentRole{resumed: state.UploadID, cycle: cycleOf(state),
				again: fmt.Sprintf("run `cargoship resume %s%s` again", shellArg(state.UploadID), flags)}
			parent, numbered, judged, err := resumeGuards(ctx, cmd.ErrOrStderr(), s3Client, readKMS, state, role, way, trusted)
			if err != nil {
				// #1786 review round 2: resumeGuards' first check found the
				// upload completed (refuseCompletedResume), so there is nothing
				// to resume. Round 4: its finding, since #1795 composed the
				// checks there. #1934: and the upload is recorded, when
				// nothing recorded it, as the resume records it below.
				if done := completedResume(cmd.OutOrStdout(), cmd.ErrOrStderr(), err); done != nil {
					store := syncManifestStore{s3: s3Client, kms: readKMS, bucket: state.Bucket, prefix: state.Prefix}
					counted := recordFoundCompleted(ctx, cmd.ErrOrStderr(), costMgr, done.UploadID,
						func() (*manifest.Manifest, error) { return storedFinal(ctx, store, done) },
						completedCost{projectID: projectID, storageClass: state.StorageClass, region: state.Region, tags: tags,
							location: cost.UploadLocation(state.Bucket, state.Prefix),
							// #3011 review, round 3: booked from no later than the
							// hold's gate counted the upload, which took over the
							// reservation the interrupted run left.
							hold: budgetHold})
					// #2880 review, round 5: nothing is left to resume.
					completedBudgetHold(cmd.ErrOrStderr(), budgetHold, counted, cost.UploadLocation(state.Bucket, state.Prefix))
					return nil
				}
				// #2880 review, round 4: a state marked refused (#2055) is
				// refused again, so the reservation, which a run of the upload
				// that stored data left for this resume, names no resume either.
				if errors.As(err, new(*refusedStateError)) {
					budgetHold.Refused(cost.UploadLocation(state.Bucket, state.Prefix))
				}
				return err
			}

			// #1959 review round 1 (F1): what the source holds now, not the
			// interrupted run's plan, so a file renamed since is stored under
			// its new name.
			// #2100 review: a warning that the state's frame size is below the
			// minimum is said once the resume's pipeline is set up, so a resume
			// refused before it stores anything doesn't say how it frames.
			var frameWarn bytes.Buffer
			cfg := newResumePipelineConfig(state, incrementalGuard(parent, s3Client, role, numbered), kmsClient, &frameWarn)
			cfg.ReadKMSClient, cfg.TrustFlags = readKMS, flags // #2381 review; #3154 review, round 4: the flags its errors name
			if err := replanResume(ctx, cmd.ErrOrStderr(), s3Client, readKMS, state, cfg, state.SourceDir,
				way, judged, trusted); err != nil {
				return err
			}
			termsafe.Printf("\n🔄 Resuming — already-uploaded chunks will be skipped.\n\n")
			pipe, err := newResumePipeline(cfg)
			if err != nil {
				if done := completedResume(cmd.OutOrStdout(), cmd.ErrOrStderr(), err); done != nil {
					// Completed since the check above. #2880 review, round 5:
					// by the run that completed it, which records it.
					completedBudgetHold(cmd.ErrOrStderr(), budgetHold, ledgerRecords(cmd.ErrOrStderr(), costMgr, done.UploadID),
						cost.UploadLocation(state.Bucket, state.Prefix))
					return nil
				}
				return fmt.Errorf("failed to create pipeline: %w", err)
			}
			// #3155 review, round 3: the lock of the upload's runs (#3137) is
			// held past a refused version's delete (refusedRun), as upload's is.
			defer func() { _ = pipe.Close() }()
			_, _ = frameWarn.WriteTo(cmd.ErrOrStderr())
			// #1628: SIGINT or SIGTERM stops the run as it stops upload's (#1244):
			// it keeps what it stored and saves the partial manifest. It ran on a
			// context nothing cancelled, so a signal killed it mid-run.
			runCtx, caughtSignal, stopSignals := signalHandler(ctx)
			boundBudgetHolds(runCtx, budgetHold)                          // #2991: its end, after a signal
			nameBudgetHold(cmd.ErrOrStderr(), budgetHold, state.UploadID) // #2880 review
			result, err := pipe.Run(runCtx, state.SourceDir)
			ranBudgetHold(cmd.ErrOrStderr(), budgetHold, result, cost.UploadLocation(state.Bucket, state.Prefix)) // #2880 review: by what the run stored
			// #2710: the handler is held until the run's cost is recorded,
			// below (holdSignals), as upload's is.
			sig := caughtSignal()
			if interruptedRun(sig, result, err) {
				stopSignals()
				return &resumeInterruptedError{&InterruptedError{Signal: sig, UploadID: state.UploadID, Manifest: manifestMayLandAt(result)}, flags}
			}
			// As the run failed on its own (#2038 review), as upload says it.
			// A run that completed stops once its cost is recorded, below, as
			// upload's does (#2754 review).
			var said os.Signal
			if sig != nil && !runCompleted(result, err) {
				warnSignalOnFailure(cmd.ErrOrStderr(), sig, "upload "+state.UploadID)
				said = sig
			}
			runErr := err
			held := holdSignals(caughtSignal, stopSignals, said, func(late os.Signal) {
				warnRunSignal(cmd.ErrOrStderr(), late, state.UploadID, result, runErr)
			})
			defer held.end()
			if err != nil {
				return fmt.Errorf("resume failed: %w", err)
			}
			if !result.Success {
				// #1625: the version it builds on changed while it ran, so this
				// one wasn't recorded, and what it stored is removed, as upload
				// does. Or another upload took its version number while it ran,
				// or that couldn't be checked.
				// #2050 review round 1: a cycle's leftovers are recorded as the
				// resume records the upload below.
				if refused := refusedRun(ctx, s3Client, state.Bucket, state.Prefix, state.UploadID, result.Errors, role, state,
					heldRecorder(runCtx, cmd.ErrOrStderr(), costMgr, completedCost{projectID: projectID,
						storageClass: state.StorageClass, region: state.Region, uploadID: state.UploadID, tags: tags,
						location: cost.UploadLocation(state.Bucket, state.Prefix),
						resumed:  resumedRunOf(state, result), gate: gate, hold: budgetHold, started: result.Started}), budgetHold); refused != nil { // #2199, #3011
					return refused
				}
				// #1622: the pipeline doesn't print an unconfirmed manifest's
				// error, so this one isn't hidden behind the line below.
				if u := unconfirmedManifest(result); u != nil {
					return fmt.Errorf("%w. Run cargoship resume %s%s again: it writes the manifest if it isn't stored, "+
						"and if it is, says the upload already completed, which it then is", u, shellArg(uploadID), flags)
				}
				return resumeFailure(cmd.ErrOrStderr(), uploadID, flags, result) // #1628
			}
			// #991: an interrupted upload records no cost, so the completed upload
			// is recorded whole, as upload would have. #1607: per class, as upload
			// records it (#1497): the state restores --auto-tier, and result counts
			// the chunks the interrupted runs stored too. And with its --tag values.
			// #2043 review M1: with the early deletion of what its sweep deleted.
			// #1702: its storage priced on what S3 stores of it.
			// #2199: and what the interrupted runs stored booked from when the
			// first one started.
			bytes := resumeRecordedBytes(pipe.GetManifest(), result, max(state.TotalBytes, result.TotalBytes))
			stored := resumeRecordedStored(pipe.GetManifest(), result, result.StoredBytes())
			// #2754 review, round 2: under runCtx, as upload's record is.
			recorded := recordResumeCost(runCtx, cmd.ErrOrStderr(), costMgr, completedCost{
				projectID: projectID, storageClass: state.StorageClass, region: state.Region,
				uploadID: state.UploadID, objects: result.StoredObjects(), bytes: bytes, stored: stored,
				usage: uploadClassUsage(state.StorageClass, result, bytes, stored), tags: tags,
				location: cost.UploadLocation(state.Bucket, state.Prefix), resumed: resumedRunOf(state, result), gate: gate,
				hold: budgetHold, completed: true, started: result.Started, // #3011
			}, result)
			// #2710: recorded. #2754 review: a signal caught since the run
			// stops it here, as upload's does, said once.
			if late := held.release(); late != nil {
				warnStoppedAfterRecord(cmd.ErrOrStderr(), late, state.UploadID, recorded, nil)
			} else {
				termsafe.Printf("✅ Upload %s resumed and completed.\n", uploadID)
			}
			// #2312: the copies a direct upload before v0.44.0 left, which it kept.
			printLegacyKept(cmd.OutOrStdout(), result.LegacyKept)
			return leftOutError(cmd.ErrOrStderr(), result) // #1766: the files it left out exit 1
		},
	}
	cmd.Flags().BoolVar(&ignoreBudget, "ignore-budget", false,
		"Skip the pre-resume budget/volume cap check, including the refusal when the budget store can't be loaded (#991, #1078)")
	addTrustPlaintextManifestFlag(cmd, &trustPlaintext) // #2620: the version an incremental upload builds on
	addTrustManifestKeyFlag(cmd, &trustKeys)            // #2620: and an encrypted one

	// Add subcommands
	cmd.AddCommand(newResumeListCmd())
	cmd.AddCommand(newResumeCleanCmd())

	return cmd
}

// newResumeListCmd creates the 'resume list' subcommand
func newResumeListCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Args:  cobra.NoArgs,
		Short: "List all resumable uploads",
		Long: `List all resumable uploads with their current progress.

Displays:
- Upload ID and status
- Source directory and S3 destination
- Progress (files and bytes completed)
- Time since upload started
- Estimated completion (if applicable)

A state a release before v0.58.0 saved is refused (the format floor): the
list names it after the rest, with cargoship resume clean <id>, which
removes it, and fails (exit 1). So is one a later release saved, which the
list names with the way on: upgrade cargoship, which reads it.

State files are read from ~/.cargoship/state/
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			states, skipped, err := resume.ListStates()
			if err != nil {
				return fmt.Errorf("failed to list upload states: %w", err)
			}
			refused := refuseFloorStates(cmd.ErrOrStderr(), skipped) // #1906, #3166

			if len(states) == 0 {
				if refused != nil {
					return refused
				}
				termsafe.Println("No resumable uploads found")
				termsafe.Println("\nState files are stored in ~/.cargoship/state/")
				return nil
			}

			termsafe.Printf("Found %d resumable upload(s):\n\n", len(states))

			for i, state := range states {
				termsafe.Printf("[%d] %s\n", i+1, state.UploadID)
				displayUploadInfo(state)
				termsafe.Println()
			}

			return refused
		},
	}

	return cmd
}

// newResumeCleanCmd creates the 'resume clean' subcommand
func newResumeCleanCmd() *cobra.Command {
	var (
		olderThan      string
		cleanCompleted bool
	)

	cmd := &cobra.Command{
		Use:   "clean [upload-id]",
		Args:  cobra.MaximumNArgs(1),
		Short: "Clean up old or completed upload states",
		Long: `Remove old state files to free up disk space.

By default, cleans up state files older than 24 hours.
Use --completed to remove only fully completed uploads, whatever their age.
Use --older-than to specify a custom age threshold. Give one or the other.
Give an upload ID to remove that upload's state alone, whatever its age, as
a refused resume says to. It removes a state file that can't be read too,
which the other forms skip, and warns that it couldn't be read. One a
release before v0.58.0 saved, which the format floor refuses, the other
forms leave: they clean the rest, then name it, and fail (exit 1). One a
later release saved, which the floor refuses too, no form removes, an
upload ID's included: each keeps it, its lock file and its budget
reservation, names it, says to upgrade cargoship, and fails (exit 1). A
state and the parent snapshot beside it, whichever release saved that, are
kept or removed as one. A later release's snapshot no state is left for,
the forms without an upload ID keep, name, and fail (exit 1).

A run that stopped after it stored data leaves a budget reservation, which
says to resume its upload. Removing an unfinished upload's state first marks
the reservation a run on this machine left for it as one no resume can
finish, with where the state says the upload is stored, and says so: the
refusals and budget status then say to check what it stored, delete it, and
release the reservation. Only a reservation the run left is marked, and only
one that names this machine's hostname, so machines that share a hostname, as
containers can, are taken as one. If the budget store can't be reached to
mark it, or this machine's hostname can't be had, no state is removed, and
the command fails. A state it couldn't remove has its reservation's mark
cleared again, so it says to resume the upload.

The state of an upload whose reservation a run on this machine holds, or
stopped renewing, as a run that crashed leaves it, is kept, as that
reservation says to resume it: the clean says so, and naming the upload's ID
fails. Once no run of it is running, resume it, or, to give it up, delete
what it stored, release its reservation (cargoship budget release ID), and
run the clean again.

Examples:
  # Clean states older than 24 hours (default)
  cargoship resume clean

  # Clean states older than 1 week
  cargoship resume clean --older-than 168h

  # Clean only completed uploads
  cargoship resume clean --completed

  # Remove one upload's state
  cargoship resume clean 20260721-a1b2c3d4e5f60718

State files, typically 10-50 KB, and lock files are in ~/.cargoship/state/.
It removes an upload's lock file with its state, under its lock, and keeps both while a run under this state directory holds it.
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			var maxAge time.Duration
			var err error

			// #1464: --completed removes every completed state whatever its
			// age, so --older-than was ignored with it.
			if cleanCompleted && olderThan != "" {
				return fmt.Errorf("%w: --completed and --older-than each choose which states to remove; give one", ErrUsage)
			}
			if len(args) == 1 {
				return cleanUploadState(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), os.Hostname, cleanLock, args[0],
					cleanCompleted || olderThan != "")
			}
			if olderThan != "" {
				maxAge, err = parseAge(olderThan)
				if err != nil {
					return fmt.Errorf("%w: --older-than: %w", ErrUsage, err)
				}
			} else {
				maxAge = 24 * time.Hour // Default: 24 hours
			}

			termsafe.Printf("🧹 Cleaning up upload states...\n")
			if cleanCompleted {
				termsafe.Printf("   Removing: Completed uploads\n")
			} else {
				termsafe.Printf("   Removing: States older than %s\n", maxAge)
			}
			termsafe.Println()

			kind := "old"
			var count int
			if cleanCompleted {
				kind = "completed"
				count, err = cleanCompletedStates(cmd.ErrOrStderr(), cleanLock)
			} else {
				count, err = cleanOldStates(cmd.Context(), cmd.ErrOrStderr(), os.Hostname, cleanLock, maxAge)
				var kept *keptStatesError
				if errors.As(err, &kept) {
					return err
				}
			}
			return cleanedStatesResult(count, kind, err)
		},
	}

	cmd.Flags().StringVar(&olderThan, "older-than", "", "Clean states older than duration (e.g., 24h, 7d, 168h)")
	cmd.Flags().BoolVar(&cleanCompleted, "completed", false, "Clean only completed uploads")

	return cmd
}

// cleanedStatesResult says how many states of kind, "old" or "completed",
// a `resume clean` removed, count, and returns its error, err's. #2319: one
// it couldn't remove (ErrNotRemoved) is warned of, and fails the clean, exit
// 1, after the count of those it removed. The clean said it succeeded, and
// exited 0. #3166 review round 2: so does one the format floor refused,
// which it leaves as it is, and the error names.
func cleanedStatesResult(count int, kind string, err error) error {
	switch {
	case errors.Is(err, resume.ErrNotRemoved):
		termsafe.Printf("⚠️  Removed %d %s upload state(s), but not all\n", count, kind)
		return fmt.Errorf("resume clean: %w", err)
	case floor.Refused(err):
		termsafe.Printf("⚠️  Removed %d %s upload state(s), and left each state and parent snapshot the format floor "+
			"refused\n", count, kind)
		return fmt.Errorf("resume clean: %w", err)
	case err != nil:
		return fmt.Errorf("failed to clean %s states: %w", kind, err)
	}
	termsafe.Printf("✅ Removed %d %s upload state(s)\n", count, kind)
	return nil
}

// cleanUploadState is `resume clean UPLOAD_ID`: it removes upload id's local
// resume state, and the snapshot saved beside it, whatever its age (#1795
// review round 2). A resume refused before it writes anything keeps the
// state, and says to remove it with this once what the upload stored is
// deleted; `resume clean` removed only states of an age, so it removed every
// other one that old too, or none. filtered is set when --completed or
// --older-than was given as well, which choose states another way.
//
// #2211: a state file that can't be read or parsed is removed too, and warn
// says so. LoadState failed on it, so `resume clean <id>` exited 1, the other
// forms skip such a file, and every `resume` and `resume list` warned of it
// from then on. The ID is checked first, so only the state directory's file
// for it is removed.
//
// #3004: a state of an upload no resume completed, or one that can't be
// read, marks the budget gate's reservation its run left
// (markRemovedStates). #3046 review: first, and the state is removed only
// once the mark is made: a mark that fails keeps the state, which its
// reservation still says to resume, and is the error.
//
// #3159: before the mark, it takes the lock of the upload's runs
// (cleanLock, as lock), and releasing it once the state is removed removes
// the lock file. One a run under this state directory holds, or one it can't take,
// keeps the state and the lock file, and is the error. Review, round 2:
// what it does it decides from a read of the state made holding the lock.
// From one made before, a run that completed the upload in between had its
// reservation marked as one whose unfinished state was removed. A state
// gone by then is the error, as one it never found is.
func cleanUploadState(ctx context.Context, w, warn io.Writer, hostname func() (string, error), lock cleanLocker, id string,
	filtered bool) error {
	if filtered {
		return fmt.Errorf("%w: an upload ID names the one state to remove, and --completed and --older-than choose "+
			"states another way; give one", ErrUsage)
	}
	if err := resume.ValidateUploadID(id); err != nil {
		return fmt.Errorf("%w: %w", ErrUsage, err)
	}
	_, err := resume.LoadState(id)
	if errors.Is(err, resume.ErrStateNotFound) {
		return fmt.Errorf("remove the resume state of upload %s: %w", id, err)
	}
	if err := keptNewerState(id, err); err != nil {
		return err // before the lock, whose file it would remove
	}
	// #3159: and its lock file, under its lock, which a run that holds it
	// keeps, as one it can't take does.
	l, _, err := lock(id)
	if err != nil {
		return fmt.Errorf("kept the resume state of upload %s: %w", id, err)
	}
	release := l.Release
	defer func() { _ = release() }()
	state, err := resume.LoadState(id)
	if err != nil {
		if errors.Is(err, resume.ErrStateNotFound) {
			return fmt.Errorf("remove the resume state of upload %s: it was removed meanwhile: %w", id, err)
		}
		if err := keptNewerState(id, err); err != nil {
			release = l.Unlock // #3166 review round 4: and its lock file, which Release removes
			return err
		}
		_, _ = fmt.Fprintf(warn, "⚠️  The local resume state of upload %s can't be read (%v); removing it anyway\n", id, err)
	}
	var marks stateMarks
	if state == nil || !state.IsComplete() {
		marks, err = markRemovedStates(ctx, hostname, []cost.RemovedResumeState{removedStateOf(id, state)})
		if err != nil {
			return fmt.Errorf("kept the resume state of upload %s: %w", id, err)
		}
		// #3046 review, round 3: a reservation of it a run on this
		// machine holds, or stopped renewing, says to resume it.
		if held := marks.held(id); held != nil {
			return fmt.Errorf("kept the resume state of upload %s: %s", id, heldStateText(id, *held))
		}
	}
	if err := resume.DeleteState(id); err != nil {
		err = fmt.Errorf("remove the resume state of upload %s: %w", id, err)
		return errors.Join(err, marks.settle(warn, nil))
	}
	if err := marks.settle(warn, []string{id}); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(w, "✅ Removed the resume state of upload %s\n", id)
	return nil
}

// loadStateError is `cargoship resume <id>`'s error when upload id's local
// resume state can't be loaded, err. #3166 review round 4: the format
// floor's refusal of it names its file and the way on from it
// (resume.FloorRefusal), as every other command's does.
func loadStateError(id string, err error) error {
	if refused := resume.FloorRefusal(id, err); refused != nil {
		return fmt.Errorf("can't resume upload %s: %w", id, refused)
	}
	return fmt.Errorf("failed to load upload state: %w", err)
}

// keptNewerState is the refusal of `resume clean <id>` of upload id's
// local resume state, which read, err, says a later release saved
// (floor.ErrNewer), or nil when it doesn't. #3166 review round 3: the clean
// took it for a file it couldn't read, and removed it, a state that release
// reads, with its lock file, and marked its reservation as one no resume can
// finish. It keeps all three now, and fails, exit 1, saying to upgrade.
func keptNewerState(id string, err error) error {
	if !errors.Is(err, floor.ErrNewer) {
		return nil
	}
	return fmt.Errorf("kept the resume state of upload %s: %w", id, resume.FloorRefusal(id, err))
}

// removedStateOf is upload id's resume state, state, as markRemovedStates
// marks the reservations of (#3046 review): where it says the upload is
// stored, when its first run started, and its project, when it records
// the upload's settings. nil, a state that can't be read, says none of it.
func removedStateOf(id string, state *resume.UploadState) cost.RemovedResumeState {
	s := cost.RemovedResumeState{UploadID: id}
	if state == nil {
		return s
	}
	if state.Bucket != "" {
		s.Location = cost.UploadLocation(state.Bucket, state.Prefix)
	}
	s.Started = state.StartTime
	// #3046 review, round 3: a state that records no project, as one
	// resumed with --project records none, says nothing of its project.
	if state.Settings != nil && state.Settings.ProjectID != "" {
		s.Project, s.ProjectKnown = state.Settings.ProjectID, true
	}
	return s
}

// cleanOldStates is `resume clean` and `resume clean --older-than`: it
// removes the local resume states of uploads started more than maxAge ago,
// and the completed ones, and returns how many it removed (#3004).
//
// #3004: it marks the reservations of the unfinished states it removes,
// which no resume can finish then (markRemovedStates). #3046 review: first,
// and none is removed unless they are, so none says to resume an upload
// whose state is gone. Round 3: the states it marks are the ones it
// removes, chosen once, from one cutoff: chosen again to be removed, from a
// later one, a state that came of age between the two was removed without
// its reservation marked. One a reservation a run on this machine holds or
// stopped renewing says to resume is kept, and warn says so; and the mark
// of each state it couldn't remove is cleared (stateMarks.settle). A state
// the format floor refused is left, and named in the error
// (refuseFloorStates, #3166).
//
// #3159: it takes the lock of the runs of each upload whose state it would
// remove, before the marks, and holds it until the states are removed;
// releasing it removes the lock file. One a run under this state directory holds keeps
// the state and the lock file, as such a reservation does, and warn says
// so; one it can't take does too, and the clean fails as for a state it
// couldn't remove. Review, round 2: the listing chooses the states, and
// each is judged, completed or of age, on a read made holding its lock
// (cleanLocks.fresh, with lock), so a run that completed the upload, or
// stored its state again, since the listing is judged on what it stored.
func cleanOldStates(ctx context.Context, warn io.Writer, hostname func() (string, error), lock cleanLocker,
	maxAge time.Duration) (int, error) {
	states, skipped, err := resume.ListStates()
	if err != nil {
		return 0, fmt.Errorf("failed to list states: %w", err)
	}
	refused := refuseFloorStates(warn, skipped) // #3166 review round 2
	cutoff := time.Now().Add(-maxAge)
	chosen := func(s *resume.UploadState) bool { return s.IsComplete() || s.StartTime.Before(cutoff) }
	var remove []string
	var unfinished []cost.RemovedResumeState
	locks := cleanLocks{lock: lock}
	defer locks.release()
	for _, listed := range states {
		var s *resume.UploadState
		if chosen(listed) {
			s = locks.fresh(warn, listed.UploadID, chosen)
		}
		switch {
		case s == nil:
		case s.IsComplete():
			remove = append(remove, s.UploadID)
		default:
			unfinished = append(unfinished, removedStateOf(s.UploadID, s))
		}
	}
	marks, err := markRemovedStates(ctx, hostname, unfinished)
	if err != nil {
		return 0, &keptStatesError{floor.Join(fmt.Errorf("kept every resume state, removing none: %w", err), refused,
			locks.refusals())}
	}
	for _, s := range unfinished {
		if held := marks.held(s.UploadID); held != nil {
			_, _ = fmt.Fprintf(warn, "⚠️  Kept the resume state of upload %s: %s\n", termsafe.Line(s.UploadID),
				heldStateText(s.UploadID, *held))
			continue
		}
		remove = append(remove, s.UploadID)
	}
	removed, err := resume.RemoveStates(remove, maxAge, warn)
	return len(removed), floor.Join(err, marks.settle(warn, removed), locks.err(), refused, locks.refusals())
}

// keptStatesError is the error of a clean that removed no state.
type keptStatesError struct{ err error }

func (e *keptStatesError) Error() string { return e.err.Error() }
func (e *keptStatesError) Unwrap() error { return e.err }

// stateMarks is what markRemovedStates marked, and found held, of the
// states a clean removes, on mgr's store (#3046 review, round 3).
type stateMarks struct {
	mgr    *cost.Manager
	marked cost.ResumeStatesMarked
}

// held is the reservation of upload id that a run on this machine holds,
// or stopped renewing, kept for what it stored; nil for none.
func (m stateMarks) held(id string) *cost.MarkedReservation {
	for i, r := range m.marked.Held {
		if r.UploadID == id {
			return &m.marked.Held[i]
		}
	}
	return nil
}

// heldStateText is why a clean keeps upload id's state, of which a run on
// this machine holds reservation r (#3046 review, round 3), with the ways
// on.
func heldStateText(id string, r cost.MarkedReservation) string {
	how := "holds"
	if r.Stopped {
		how = "stopped renewing, kept for what it stored until " + r.Until.UTC().Format("2006-01-02 15:04 UTC") + ","
	}
	id = termsafe.Line(id)
	return fmt.Sprintf("budget reservation %s of it, which a run of it on this machine %s says to resume it. Its run "+
		"may still be running, or may have crashed. Once no run of it is running, `cargoship resume %s` finishes the upload. "+
		"To give the upload up instead, delete what it stored (`cargoship budget status` says how), then `cargoship budget "+
		"release %s`, and run this again", termsafe.Line(r.ID), how, shellArg(id), shellArg(id))
}

// settle clears the marks of the states the clean couldn't remove after
// all (#3046 review, round 3), which their reservations say to resume
// again, and says, on warn, which it marked of those it removed, the ids
// of the states whose removal returned. A mark left on a state still there
// said no resume could finish its upload, and to delete what it stored and
// release it. A clear that fails is the error. Round 4: gone is what
// removed says, not a look for the file, which a state directory that
// can't be searched fails, as it fails the removal.
func (m stateMarks) settle(warn io.Writer, removed []string) error {
	var still []cost.MarkedReservation
	var ids []string
	for _, r := range m.marked.Marked {
		if !slices.Contains(removed, r.UploadID) {
			still = append(still, r)
			if id := termsafe.Line(r.UploadID); !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	for _, id := range m.marked.MarkedUploads() {
		if slices.Contains(removed, id) {
			_, _ = fmt.Fprintf(warn, "⚠️  budget check: upload %s's budget reservation holds data a stopped run of it stored that "+
				"no record counts, and with its resume state removed, no resume can finish it: `cargoship budget status` says "+
				"how to check what it stored, delete it, and then release the reservation\n", termsafe.Line(id))
		}
	}
	if len(still) == 0 {
		return nil
	}
	if err := m.mgr.UnmarkResumeStatesRemoved(still...); err != nil {
		// Round 5: a mark the clear couldn't find is no store's failure, so
		// running this again doesn't clear it.
		again := "; run this again once the budget store can be reached"
		if errors.Is(err, cost.ErrMarkNotCleared) {
			again = ""
		}
		return fmt.Errorf("the resume state of upload %s is still here, but the mark on its budget reservation that says "+
			"no resume can finish it couldn't be cleared: it says to delete what the upload stored and release it, though "+
			"`cargoship resume` can finish it%s: %w", strings.Join(ids, ", "), again, err)
	}
	return nil
}

// markRemovedStates marks the budget gate's reservations of removed, the
// uploads whose unfinished local resume states `resume clean` removes, as
// ones whose resume state is gone (cost.Manager.MarkResumeStatesRemoved,
// #3004). A run that stopped with data stored left its reservation saying
// to resume the upload (`cargoship resume ID`), which then fails with no
// state to load, and every later refusal and `budget status` said it too:
// they now give the ways on of one no resume can finish, to see what it
// stored, delete it, and release it (settle says which it marked). #3046
// review: a mark that fails is the error, and the caller keeps the states,
// which those reservations still say to resume. With no budget store there
// is nothing to mark.
//
// Round 3: so is a host name, hostname's, that can't be had: the
// reservations a run on this machine left name it, and with none, none
// can be told to be this machine's. And it returns what it marked, for the
// caller to clear the marks of states it couldn't remove (settle), and the
// reservations it found a run on this machine holds, whose states the
// caller keeps.
func markRemovedStates(ctx context.Context, hostname func() (string, error), removed []cost.RemovedResumeState) (stateMarks, error) {
	if len(removed) == 0 || !budgetStoreExists() {
		return stateMarks{}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ids := make([]string, 0, len(removed))
	for _, s := range removed {
		ids = append(ids, termsafe.Line(s.UploadID))
	}
	host, err := hostname()
	if err == nil && host == "" {
		err = errors.New("it is empty")
	}
	if err != nil {
		return stateMarks{}, fmt.Errorf("this machine's host name can't be had (%w), and the budget gate's reservations a run "+
			"on it left name it, so those of upload %s can't be told apart to be marked as having no resume state; one would "+
			"go on saying to resume it, which fails once its state is gone", err, strings.Join(ids, ", "))
	}
	failed := func(err error) error {
		return fmt.Errorf("the budget gate's reservations of upload %s couldn't be marked as having no resume state, so one "+
			"a stopped run of it left would go on saying to resume it, which fails once its state is gone; run this again "+
			"once the budget store can be reached: %w", strings.Join(ids, ", "), err)
	}
	mgr, err := loadCostManager(ctx)
	if err != nil {
		return stateMarks{}, failed(err)
	}
	marked, err := mgr.MarkResumeStatesRemoved(host, removed...)
	if err != nil {
		return stateMarks{}, failed(err)
	}
	return stateMarks{mgr: mgr, marked: marked}, nil
}

// resumeFailure is the error of a resume whose upload failed (#1628): it said
// only "resume did not complete successfully", and dropped the errors that
// said why. The first five are listed on warn, as upload lists them, and the
// error carries the first. A failed resume keeps what it stored and its
// state, so running it again continues it, with flags, the trust flags it
// was given (resumeTrust, #2620 review).
//
// The #3154 review, round 2: of a final manifest stored at the upload's key
// as the resume ran, it added that advice, though a resume run again finds
// that manifest and says the upload completed, which only verify --deep can
// say. That error is returned as it is (storedWhileResuming), and names
// the trust flags the resume was given (round 3, 1), which the pipeline
// puts in it (round 4, 1: PipelineConfig.TrustFlags).
func resumeFailure(warn io.Writer, uploadID, flags string, result *pipeline.Result) error {
	if s := storedWhileResuming(result); s != nil {
		return s
	}
	if len(result.Errors) == 0 {
		return fmt.Errorf("resume of upload %s did not complete, and reported no error", uploadID)
	}
	_, _ = fmt.Fprintf(warn, "\n❌ Resume failed\n   Errors: %d\n", len(result.Errors))
	for i, err := range result.Errors {
		if i == 5 {
			_, _ = fmt.Fprintf(warn, "   ... and %d more errors\n", len(result.Errors)-5)
			break
		}
		_, _ = fmt.Fprintf(warn, "   • %v\n", err)
	}
	return fmt.Errorf("resume of upload %s failed with %d error(s), the first: %w. What it stored and its state are kept: "+
		"fix the cause and run `cargoship resume %s%s` again", uploadID, len(result.Errors), result.Errors[0],
		shellArg(uploadID), flags)
}

// storedWhileResuming returns the error of result's resume whose final
// manifest's write found a final manifest stored at the upload's key while
// it ran, nil when it has none (pipeline.ManifestStoredWhileResumingError,
// #3154). Each command that resumes returns it as it is: it says how to
// judge that manifest, and a command's own advice to run the resume again
// would have the resume say the upload completed, unjudged.
//
// The #3154 review, round 4, 1: the pipeline builds it complete, with the
// trust flags the resume was given (PipelineConfig.TrustFlags), so the
// pipeline's own print of it, the command's list of the run's errors and
// this one are the same. Round 3 added them here, to this one alone, so
// stderr named the commands bare first.
func storedWhileResuming(result *pipeline.Result) error {
	if result == nil {
		return nil
	}
	for _, err := range result.Errors {
		var s *pipeline.ManifestStoredWhileResumingError
		if errors.As(err, &s) {
			return s
		}
	}
	return nil
}

// pipelineFailure is the error of an upload or create upload run whose
// pipeline completed with errors, with what its cleanup left in S3 (#1359),
// or a resume's of a final manifest stored while it ran, as it is
// (storedWhileResuming).
func pipelineFailure(result *pipeline.Result) error {
	if s := storedWhileResuming(result); s != nil {
		return s
	}
	if cerr := result.CleanupError(); cerr != nil {
		return fmt.Errorf("pipeline completed with %d errors; %w", len(result.Errors), cerr)
	}
	return fmt.Errorf("pipeline completed with %d errors", len(result.Errors))
}

// resumeInterruptedError is a `cargoship resume` that SIGINT or SIGTERM
// stopped (#1628). It unwraps to the *InterruptedError, so it exits 130 or
// 143, and names the command that continues it. #2620 review: flags are the
// trust flags the resume was given (resumeTrust), which that command repeats.
// It named `cargoship resume U` alone, which refuses the version they trust.
type resumeInterruptedError struct {
	*InterruptedError
	flags string
}

// Error names the signal, and the command that continues the resume. #3182:
// one the signal stopped as it wrote the final manifest, which S3 may yet
// store, says so, and that the upload mustn't be deleted.
func (e *resumeInterruptedError) Error() string {
	if e.Manifest != "" {
		return fmt.Sprintf("resume of upload %s interrupted by %s as it wrote the final manifest, which S3 may yet store "+
			"at %s. Nothing was deleted: the chunks stored so far and the resume state are kept; run `cargoship resume "+
			"%s%s` again: %s", e.UploadID, signalName(e.Signal), e.Manifest, shellArg(e.UploadID), e.flags, resumeFinishes)
	}
	return fmt.Sprintf("resume of upload %s interrupted by %s: the chunks stored so far and the resume state are kept; "+
		"run `cargoship resume %s%s` to continue it", e.UploadID, signalName(e.Signal), shellArg(e.UploadID), e.flags)
}

// Unwrap returns the *InterruptedError, whose exit code is 130 for SIGINT and
// 143 for SIGTERM.
func (e *resumeInterruptedError) Unwrap() error { return e.InterruptedError }

// requireResumeEncryption enforces the config file's security.require_encryption
// for `resume` (#1459). A resume stores the rest of the upload under the key the
// upload started with, which the saved state records; it can't take a new one,
// since the chunks already stored would stay unencrypted under a manifest that
// says otherwise. So an upload started without a key is refused, and has to be
// started again with one.
func requireResumeEncryption(s *config.FileSettings, state *resume.UploadState) error {
	return requireStartedEncryption(s, state, "resume",
		"start it again with a key ('cargoship upload SOURCE s3://BUCKET/PREFIX --kms-key-id KEY --force-restart')")
}

// requireStartedEncryption is requireResumeEncryption for command, which
// resumes the upload state started: restart says how command starts a new
// upload with a key instead (#1624 review round 3). Pointing a resume at
// --kms-key-id or storage.kms_key_id led into the resume's own refusal,
// since a resume takes only the key the upload started with.
func requireStartedEncryption(s *config.FileSettings, state *resume.UploadState, command, restart string) error {
	err := requireEncryption(s, state.KMSKeyID, command)
	if err == nil || s.SSEDisabled {
		return err
	}
	return fmt.Errorf("%w: %s sets security.require_encryption, and upload %s was started without a KMS key, "+
		"so resuming it would store the rest unencrypted too; %s", ErrUsage, s.Path, state.UploadID, restart)
}

// restartWithKey says how `upload` starts a new upload with a key, for a
// resume refused for starting without one (requireStartedEncryption).
const restartWithKey = "use --force-restart, with --kms-key-id or storage.kms_key_id, to start a new upload with a key"

// settleResume returns what an `upload --resume` of state keeps (keptOnResume),
// after security.require_encryption is checked against the key the resume
// takes (requireStartedEncryption, #1624 review round 3). That check is first,
// since only a new upload can take a key the upload started without.
// answered is set when the user answered "yes" at the prompt: either refusal
// then says that answering no starts a new upload, as resuming.md promises
// (#1628 review). #1684 review: the encryption refusal didn't say it.
func settleResume(settings *config.FileSettings, state *resume.UploadState, asked resumeAsked, answered bool) (resumeKept, error) {
	err := requireStartedEncryption(settings, state, "upload", restartWithKey)
	var kept resumeKept
	if err == nil {
		kept, err = keptOnResume(state, asked)
	}
	if err != nil && answered {
		return resumeKept{}, fmt.Errorf("%w. Answering no to the prompt starts a new upload instead", err)
	}
	return kept, err
}

// resumeParentRefusal is err, the refusal of a resume whose interrupted
// incremental upload builds on a version that is gone or was rewritten
// (#1625): the upload can't be completed, so the refusal says how to delete
// the objects it stored, which nothing else removes, and its local resume
// state (keptResume). So is one on a version missing data objects of its own
// (#1761 review round 2), after which the version's delete, if one was
// interrupted, is said (round 3): it is refused while the upload's partial
// manifest names the version, so it goes second. Any other err (the version
// couldn't be listed, or the --prev-manifest file was judged because the
// stored manifest couldn't be read, which can't tell a rebalance from a
// delete) is returned as it is.
//
// #1795 review round 2: the state is kept. The refusal comes before the
// resume writes anything, and removed it, so `cargoship resume` and `create
// upload --resume` dropped the record of what the upload stored, where
// `upload --resume`, which refused a deleted version sooner, kept it.
func resumeParentRefusal(state *resume.UploadState, err error) error {
	var changed *parentChangedError
	if errors.As(err, &changed) {
		return keptResume(err, state, "")
	}
	var lost *incrementalParentDataError
	if errors.As(err, &lost) && lost.unread == nil {
		return keptResume(err, state, lost.then())
	}
	return err
}

// refusedStateError is the refusal of a resume of an upload whose run's
// check of parent, the version it builds on, refused the version it stored
// and left what it stored (#2055): what stays is counted by the budget when
// one records it (refusedCycleVersion, refusedCycleResume, refusedIncremental),
// and a completed upload would be counted again.
//
// #2060 review round 1: it is said by what the check found (what, from the
// mark), and for role, whose remedy is the way on: a ghostship cycle's agent,
// the same `cargoship sync`, or an upload's `upload --incremental`. A check
// that couldn't run (checkErr) found no change, so the refusal says that it
// was refused all the same, and why; it said the version had changed.
type refusedStateError struct {
	uploadID, parent, what, checkErr string
	role                             parentRole
}

// Error says why the upload can't be completed.
func (e *refusedStateError) Error() string {
	what := e.what
	if what == "" {
		what = "changed"
	}
	if e.checkErr != "" {
		return fmt.Sprintf("the version upload %s builds on (upload %s) %s just before a run of it would have written "+
			"its manifest (%s), so that run recorded no version, though nothing showed the version changed. What the "+
			"run stored is left, and counted when a budget records it, so completing the upload would count it a "+
			"second time, and it can't be recorded. %s", e.uploadID, e.parent, what, e.checkErr, e.role.remedy())
	}
	return fmt.Sprintf("the version upload %s builds on (upload %s) %s while a run of it stored its objects, so the "+
		"check just before its manifest was written refused the version, and it can't be recorded. %s",
		e.uploadID, e.parent, what, e.role.remedy())
}

// keptResume is err, the refusal of a resume of state's upload before it
// writes anything, when the upload can't be completed (#1795 review round 2),
// with the commands that delete what the upload stored and its local resume
// state, which is kept: nothing removes either by itself before the resume
// writes something. then, if not "", is what to run once what the upload
// stored is deleted (#1761 review round 3).
func keptResume(err error, state *resume.UploadState, then string) error {
	del := fmt.Sprintf("delete what it stored with `cargoship delete %s`",
		shellArg("s3://"+state.Bucket+"/"+manifest.UploadsPrefix(state.Prefix)+state.UploadID))
	clean := "its local resume state with `cargoship resume clean " + shellArg(state.UploadID) + "`"
	if then == "" {
		return fmt.Errorf("%w. Upload %s can't be resumed. Nothing was written, and its local resume state is kept; "+
			"%s, and %s", err, state.UploadID, del, clean)
	}
	// What the upload stored goes first, as then says.
	return fmt.Errorf("%w. Upload %s can't be resumed. Nothing was written, and its local resume state is kept; "+
		"remove %s, and %s first. %s", err, state.UploadID, clean, del, then)
}

// abandonResume is err, the refusal of a resume of state's upload, which
// can't be completed (#1625), after removing the upload's local resume
// state, with how to delete what the upload stored: #3155 review, round 3,
// the delete's dry run first, as the reservation the resume leaves names it
// (refusedDeleteWay). Only a refusal once the resume has written something
// removes the state (#1795 review round 2); one before then keeps it
// (keptResume).
func abandonResume(err error, state *resume.UploadState) error {
	// #3155 review, round 3: the dry run first, as the reservation the
	// refused resume leaves names it, which tells an upload another run
	// completed (refusedDeleteWay).
	del := "to delete what it stored, " + refusedDeleteWay(state.Bucket, state.Prefix, state.UploadID)
	if derr := resume.DeleteState(state.UploadID); derr != nil {
		return fmt.Errorf("%w. Upload %s can't be resumed, and its local resume state couldn't be removed (%w); %s",
			err, state.UploadID, derr, del)
	}
	return fmt.Errorf("%w. Upload %s can't be resumed, so its local resume state was removed; %s", err, state.UploadID, del)
}

// refuseCompletedResume returns a *pipeline.CompletedUploadError when state's
// upload already completed, its final manifest stored, as the pipeline does
// (#904): a resumed run would overwrite its chunks and manifest, and there is
// nothing to resume. A HEAD that fails other than with NotFound returns its
// error, as the pipeline's does, since it can't rule that out, and marks
// nothing (#1786 review round 2). The caller reports the upload complete and
// succeeds (completedResume).
//
// #1625 review round 3: both resumes run it before resumeChecks, which judge
// the upload as an interrupted one. A complete upload whose resume state was
// kept (the run stopped after its manifest was stored) was refused when a
// later version had taken a number after its own, or a prune had rewritten
// the version it builds on, and the refusal removed its state and said to
// delete what it stored: `cargoship delete` then removed a complete version.
//
// #1756: the upload's local resume state is marked completed
// (resume.MarkFoundCompleted), so `resume clean --completed` removes it.
func refuseCompletedResume(ctx context.Context, client manifest.S3ObjectReader, state *resume.UploadState) error {
	for _, key := range manifest.ManifestObjectKeys(state.Prefix, state.UploadID) {
		_, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(state.Bucket), Key: aws.String(key)})
		switch {
		case err == nil:
			return pipeline.FoundCompleted(state.UploadID, state.Bucket, key, state.IsComplete()).OrRefusal() // #3166
		case !manifest.IsNotFound(err):
			return fmt.Errorf("check whether upload %s already completed (s3://%s/%s; HeadObject on a missing key "+
				"returns 403 without s3:ListBucket): %w", state.UploadID, state.Bucket, key, err)
		}
	}
	return nil
}

// completedResume reports err when it is a resume's finding that its upload
// already completed (pipeline.CompletedUploadError), and returns it: there is
// nothing to resume, so the command succeeds (#1786 review round 2), as
// `cargoship resume ID` does for a state marked completed. It refused with
// exit 1, so a retry loop around `upload --resume` never ended. A state that
// couldn't be marked completed is a warning, on stderr, with the files to
// delete. It returns nil for any other err.
func completedResume(out, warn io.Writer, err error) *pipeline.CompletedUploadError {
	var done *pipeline.CompletedUploadError
	if !errors.As(err, &done) {
		return nil
	}
	reportCompleted(out, warn, done)
	return done
}

// reportCompleted says on out that done's upload already completed, with
// what was found of its local resume state, and on warn that the state
// couldn't be marked completed, if so.
func reportCompleted(out, warn io.Writer, done *pipeline.CompletedUploadError) {
	_, _ = fmt.Fprintf(out, "\n✅ Upload %s already completed — nothing to resume: its final manifest s3://%s/%s is stored.\n",
		done.UploadID, done.Bucket, done.Key)
	if done.Note != "" {
		_, _ = fmt.Fprintf(out, "   %s.\n", done.Note)
	}
	if done.MarkErr != nil {
		_, _ = fmt.Fprintf(warn, "⚠️  Warning: %v\n", done.MarkErr)
	}
}

// resumeChecks runs the checks a resume of state's interrupted upload makes
// before it uploads anything, for `cargoship resume` and `upload --resume`
// alike (#1625): the version it builds on, against the snapshot the upload
// saved when it started (resumedParent), and its version number
// (versionCheck). It returns that version's check and the number's, to
// run again just before the manifest is written (incrementalGuard); each is
// nil when there is nothing to check. A refusal keeps the local state, as
// any refusal before the resume writes anything does (keptResume, #1795
// review round 2). resumeGuards runs it after refuseCompletedResume: these
// checks judge an interrupted upload.
//
// readKMS reads the destination's versions, also when the resumed upload
// isn't encrypted (#1625 review): one that is may hold its version number.
// role is the resume's, which a check that can't run just before the
// manifest is written says to run again. local is the --prev-manifest file
// `upload --resume` was given, nil for `cargoship resume` (resumedParent).
func resumeChecks(ctx context.Context, warn io.Writer, client *s3.Client, readKMS *kms.Client,
	state *resume.UploadState, role parentRole, local *manifest.Manifest) (parent *syncParent, numbered *numberCheck, err error) {
	if state.Settings != nil && state.Settings.PreviousUploadID != "" {
		if parent, err = resumedParent(ctx, warn, client, readKMS, state, local); err != nil {
			// #2121 review L1: a check that couldn't run shows no change, so
			// the upload can be resumed once it can, as at the write
			// (refusedIncremental). It said the upload can't be resumed, and
			// to delete what it stored, after an empty "run again".
			var unrun *incrementalParentChangedError
			if errors.As(err, &unrun) && unrun.changed.err != nil {
				return nil, nil, &incrementalParentChangedError{role: role, changed: unrun.changed, at: unrun.at}
			}
			return nil, nil, resumeParentRefusal(state, err)
		}
	}
	vc := &versionCheck{client: client, readKMS: readKMS, state: state, role: role, warn: warn,
		unreadable: map[string]bool{}, undetermined: map[string]bool{}}
	if err := vc.before(ctx); err != nil {
		return nil, nil, beforeRefusal(err, state)
	}
	if s := state.Settings; s != nil && s.DatasetID != "" && s.VersionOrdinal > 1 {
		numbered = &numberCheck{prefix: state.Prefix, uploadID: state.UploadID, check: vc.atWrite}
	}
	return parent, numbered, nil
}

// beforeRefusal is resumeChecks' refusal when err, the version check before
// the resume uploads anything, refuses it. Only a number another upload holds
// (*versionTakenError) shows the resume can't complete, so only its refusal
// says to delete what the upload stored and its local state (keptResume).
// Any other refusal is returned as it is: a denied listing
// (*versionUnlistedError, #1759 review round 4) shows nothing about the
// upload, and with the permission the resume can complete. #1778: every
// refusal but that one was abandoned. #1795 review round 2: none removes the
// state now, since the resume has written nothing.
func beforeRefusal(err error, state *resume.UploadState) error {
	var taken *versionTakenError
	if errors.As(err, &taken) {
		return keptResume(err, state, "")
	}
	return err
}

// resumeTrustApplies refuses, as a usage error, `cargoship resume`'s
// --trust-plaintext-manifest and --trust-manifest-key for an upload, state's,
// that builds on no version (#2620): they judge only the version an
// incremental upload builds on, so either would be taken and do nothing, as
// upload refuses them without --incremental.
func resumeTrustApplies(cmd *cobra.Command, state *resume.UploadState) error {
	if state.Settings != nil && state.Settings.PreviousUploadID != "" {
		return nil
	}
	return flagsApplyOnly(cmd, "for an upload that builds on a version (an incremental upload, or a sync's), and upload "+
		state.UploadID+" builds on none", askingFlags(cmd, "trust-plaintext-manifest", "trust-manifest-key")...)
}

// prevFile is what `upload --resume` takes of the version the upload builds
// on (#1795 review round 2): its --prev-manifest file, m,
// --trust-plaintext-manifest, trust, and --allow-mixed-roots, allowMixed
// (#1827), and --trust-manifest-key, trustKeys (#2363). `cargoship resume`
// takes trust and trustKeys (#2620), and `create upload --resume` none of it:
// the zero value is its.
type prevFile struct {
	m          *manifest.Manifest
	trust      bool
	allowMixed bool
	trustKeys  []string
}

// resumeGuards runs the checks every resume of state's interrupted upload
// makes before it uploads anything: `upload --resume`, `cargoship resume` and
// `create upload --resume` (#1740). They are that the upload hasn't completed
// (refuseCompletedResume), resumeChecks, and the judgment of the version the
// upload builds on and of the dataset's versions it would follow as HEAD
// (judgeResumedVersion). It returns resumeChecks' checks, to run again just
// before the manifest is written (incrementalGuard). way says how past the
// judgment's refusals; given is upload's --prev-manifest, the zero prevFile
// for the others.
//
// #1795 review round 2: one composition, for all three. upload ran its own
// sequence, its --incremental checks and then resumeChecks, and this one, the
// other two's, lacked its checks of the dataset's newer versions
// (refuseHeadDowngrade, refuseUnreadHeadDowngrade). So an interrupted
// plaintext version numbered after an encrypted one was refused by `upload
// --resume`, and recorded as HEAD above it by `cargoship resume` and `create
// upload --resume`.
//
// The version is judged after resumeChecks, so one that is gone or was
// rewritten is refused as resumeChecks refuses it. Every refusal keeps the
// local state: nothing has been written.
//
// #1786 review round 4: an upload that already completed returns
// refuseCompletedResume's *pipeline.CompletedUploadError, which is no
// refusal: each caller reports the upload complete and succeeds
// (completedResume, completedSinceCheck, settleCompleted).
//
// #2055: a state marked refused (resume.UploadState.RefusedParent) is
// refused next, with no snapshot of the version it builds on too, and keeps
// its local state (keptResume).
//
// #2363 review 2: it returns the version judgeResumedVersion judged too, for
// the resume's plan (replanResume).
func resumeGuards(ctx context.Context, warn io.Writer, client *s3.Client, readKMS *kms.Client,
	state *resume.UploadState, role parentRole, way incrementalWay, given prevFile) (*syncParent, *numberCheck, judgedVersion,
	error) {
	if err := refuseCompletedResume(ctx, client, state); err != nil { // #1625 review round 3
		return nil, nil, judgedVersion{}, err
	}
	if state.RefusedParent != "" {
		return nil, nil, judgedVersion{}, keptResume(&refusedStateError{uploadID: state.UploadID,
			parent: state.RefusedParent, what: state.RefusedWhat, checkErr: state.RefusedErr, role: role}, state, "")
	}
	parent, numbered, err := resumeChecks(ctx, warn, client, readKMS, state, role, given.m)
	if err != nil {
		return nil, nil, judgedVersion{}, err
	}
	judged, err := judgeResumedVersion(ctx, warn, client, readKMS, state, way, given)
	if err != nil {
		return nil, nil, judgedVersion{}, err
	}
	return parent, numbered, judged, nil
}

// keepResumedRun gives config, upload --resume's pipeline config of state's
// upload, what the run keeps of it: the provenance it was started with
// (pipeline.KeepRecordedProvenance, #2202), and the trust flags this run was
// given, as each `cargoship resume` it names repeats them (resumeTrust).
// The errors the pipeline builds name them (#3154 review, round 4, 1).
func keepResumedRun(config *pipeline.PipelineConfig, state *resume.UploadState, given prevFile) {
	pipeline.KeepRecordedProvenance(config, state)
	config.TrustFlags = resumeTrust(state, given)
}

// resumeTrust is the trust flags given, the --trust-plaintext-manifest and
// --trust-manifest-key of a `cargoship resume` of state's upload, as that
// command takes them (resumeTrustFlags): none for an upload that builds on no
// version, which refuses them (resumeTrustApplies).
func resumeTrust(state *resume.UploadState, given prevFile) string {
	prev := ""
	if state != nil && state.Settings != nil {
		prev = state.Settings.PreviousUploadID
	}
	return resumeTrustFlags(prev, given.trust, given.trustKeys)
}

// resumedParentCheck is the check a resume of state makes of the version the
// upload builds on, and of that version's chain: under the key the upload
// seals with, and the trust given, the resume's --trust-plaintext-manifest
// and --trust-manifest-key. judgeResumedVersion and replanResume judge with
// the one check (#2620 review), so the chain the plan takes files from is
// trusted as the version was.
func resumedParentCheck(warn io.Writer, state *resume.UploadState, given prevFile) parentCheck {
	return parentCheck{trust: given.trust, notes: warn, trustKeys: given.trustKeys,
		writerKeys: writerKeysOf(state.KMSKeyID), seals: state.EncryptManifest}
}

// judgedVersion is the version a resume builds on as judgeResumedVersion
// judged it (#2363 review 2): m, read from src, its manifest object, or
// given as upload's --prev-manifest (the zero src). Its zero value is none:
// the upload builds on none, or the role can't read it.
type judgedVersion struct {
	m   *manifest.Manifest
	src manifest.ManifestSource
}

// judgeResumedVersion judges the version state's interrupted incremental
// upload builds on as `upload --incremental` judges its --prev-manifest when
// it starts (#1652): no weaker encryption than it (refuseIncrementalDowngrade),
// a chain a restore trusts (judgeIncrementalParent), and no weaker encryption
// than any version of the dataset the upload would follow as HEAD
// (refuseHeadDowngrade, refuseUnreadHeadDowngrade, #1652 review). The
// upload's encryption is the one it started with, which every resume keeps.
//
// The version is given.m, upload's --prev-manifest, which upload judged, or
// for a resume that takes none, the version read from the destination as a
// restore reads it (#1740). A role that can't read that gets a warning and no
// judgment, as upload's chain role does (incrementalRole). way says how past
// a refusal. It returns the version it judged, as it read it (#2363 review
// 2), which the resume plans on.
func judgeResumedVersion(ctx context.Context, warn io.Writer, client *s3.Client, readKMS *kms.Client,
	state *resume.UploadState, way incrementalWay, given prevFile) (judgedVersion, error) {
	if state.Settings == nil || state.Settings.PreviousUploadID == "" {
		return judgedVersion{}, nil
	}
	id, role := state.Settings.PreviousUploadID, way.chain()
	store := syncManifestStore{s3: client, kms: readKMS, bucket: state.Bucket, prefix: state.Prefix,
		parent: resumedParentCheck(warn, state, given)} // #2363
	prev := given.m
	var read manifest.ManifestSource // #2363 review: judged as read, not read again
	if prev == nil || prev.UploadID != id {
		var err error
		prev, read, err = store.readVersion(ctx, id, state.EncryptManifest)
		switch {
		case isAccessDenied(err):
			_, _ = fmt.Fprintf(warn, "⚠️  the manifest of upload %s, %s, can't be read (%v), so its version chain isn't "+
				"checked as a restore would check it, nor its encryption and the dataset's newer versions' against "+
				"this upload's\n", id, role.name, err)
			return judgedVersion{}, nil
		case err != nil:
			// #3166 review round 10, rule H: fixing it is no way on from a
			// manifest the format floor refuses, whose refusal gives its own.
			fix := "fix it and retry, or "
			if floor.Refused(err) {
				fix = ""
			}
			return judgedVersion{}, fmt.Errorf("upload refused: read the manifest of upload %s, %s: %w. Until it can be "+
				"read, a version built on it might not restore the files it doesn't change; %s%s", id, role.name, err,
				fix, way.full())
		}
	}
	if err := refuseIncrementalDowngrade(prev, state.KMSKeyID, state.EncryptManifest, way); err != nil {
		return judgedVersion{}, err
	}
	chain, err := judgeIncrementalParentRead(ctx, store, prev, read, way)
	if err != nil {
		return judgedVersion{}, err
	}
	// #1827: and its source roots, as `upload --incremental` checks them,
	// under the --allow-mixed-roots the upload was run with, which its state
	// records, or this run's.
	rule := resumedMixedRootsRule(state, given.allowMixed)
	if err := refuseMixedRoot(warn, prev, state.SourceDir, rule, way); err != nil {
		return judgedVersion{}, err
	}
	if err := refuseMixedChain(warn, prev, chain, rule, way); err != nil {
		return judgedVersion{}, err
	}
	// #2151: and the keys its readers would read its chain's objects at.
	if err := refuseMisreadChain(state.Bucket, state.Prefix, chain, way.full()); err != nil {
		return judgedVersion{}, fmt.Errorf("upload refused: %w", err)
	}
	heads := resumedHeads(ctx, warn, store, prev, state)
	// #3166 review round 11: nor past a manifest the format floor refuses,
	// which may be one, as `upload --incremental` is refused on it. Only
	// `upload --resume` was, by upload's own check, so `cargoship resume`
	// and `create upload --resume` went on, or refused it as a usage error
	// that said to make it readable (refuseUnreadHeadDowngrade).
	if err := refuseFloorUnread(heads.unread, way); err != nil {
		return judgedVersion{}, err
	}
	if err := refuseHeadDowngrade(heads.versions, id, state.KMSKeyID, state.EncryptManifest, way); err != nil {
		return judgedVersion{}, err
	}
	if err := refuseUnreadHeadDowngrade(ctx, client, state.Bucket, state.Prefix, heads.unread, state.KMSKeyID,
		state.EncryptManifest, way); err != nil {
		return judgedVersion{}, err
	}
	return judgedVersion{m: prev, src: read}, nil
}

// resumedHeads returns the versions of prev's dataset that state's upload, a
// version built on prev, would follow as HEAD, as versionFromHead finds them
// for `upload --incremental` (#1795 review round 2): those numbered at or
// after prev, and the manifests under the destination that can't be read,
// any of which may be one. When the destination can't be listed, it warns
// and returns none.
func resumedHeads(ctx context.Context, warn io.Writer, store syncManifestStore, prev *manifest.Manifest,
	state *resume.UploadState) datasetHeads {
	var heads datasetHeads
	all, err := manifest.ListAllManifestsWithDecryption(ctx, store.s3, store.kmsClient(), store.bucket, store.prefix)
	var unreadable *manifest.UnreadableManifestsError
	switch {
	case errors.As(err, &unreadable):
		for _, u := range unreadable.Manifests {
			if u.UploadID != prev.UploadID && u.UploadID != state.UploadID {
				heads.unread = append(heads.unread, u)
			}
		}
	case err != nil:
		_, _ = fmt.Fprintf(warn, "⚠️  the destination's versions can't be listed (%v), so upload %s's encryption isn't "+
			"checked against the dataset's versions numbered after upload %s\n", err, state.UploadID, prev.UploadID)
		return heads
	}
	datasetID, _, ok := manifest.NextFullVersion(ctx, prev, all)
	if !ok || (state.Settings.DatasetID != "" && datasetID != state.Settings.DatasetID) {
		return heads
	}
	heads.versions = datasetVersions(ctx, all, prev, datasetID, max(prev.VersionOrdinal, 1))
	return heads
}

// resumedParent returns the check of the version state's interrupted
// incremental upload builds on (#1625), to run now and again just before the
// manifest is written. It checks the version against the snapshot the upload
// saved when it started, so a delete or rewrite of it between the
// interruption and the resume is seen. A `cargoship sync` or ghostship cycle
// saves one too (#1773). A state with no snapshot (saved before v0.52.0, or by
// an upload or cycle that couldn't list the version), or with one the resume can't use (it can't
// be read, or it is of another version), gets one taken now, and saved for a
// resume after this one (#1625 review), and a warning that a rewrite made
// before the resume isn't seen. A role that can't list the destination gets a
// warning and no check, as upload does (#1562).
//
// #1761 review round 2: with no snapshot, the version is checked for data
// objects a `cargoship delete` removed, against its stored manifest (read
// with readKMS), as `upload --incremental` checks it when it starts (#1746).
// The snapshot stood for that check, so a resume without one built on a
// version whose data was gone.
//
// #1761 review round 3: local, the --prev-manifest file `upload --resume` was
// given (nil for `cargoship resume`), is what a stored manifest S3 or KMS
// refuses to read is judged by instead, as `upload --incremental` judges it.
// It was never passed, so a write-only role got no check. A file of another
// version is not used.
func resumedParent(ctx context.Context, warn io.Writer, client *s3.Client, readKMS *kms.Client,
	state *resume.UploadState, local *manifest.Manifest) (*syncParent, error) {
	id, role := state.Settings.PreviousUploadID, parentRole{resumed: state.UploadID, cycle: cycleOf(state)}
	if local != nil && local.UploadID != id {
		local = nil
	}
	saved, err := resume.LoadParentSnapshot(state.UploadID)
	var why string
	switch {
	case floor.Refused(err): // #3166 review round 4: a refusal, as keepResumedState's, not one to take anew
		return nil, fmt.Errorf("can't resume upload %s: %w", state.UploadID, resume.ParentSnapshotFloorRefusal(state.UploadID, err))
	case err != nil:
		// #1625 review: it failed every resume of the upload the same way.
		why = fmt.Sprintf("upload %s's snapshot of the version it builds on (upload %s), as it was when the upload "+
			"started, can't be read (%v)", state.UploadID, id, err)
	case saved != nil && saved.UploadID != id:
		why = fmt.Sprintf("upload %s's snapshot of the version it builds on is of upload %s, not of upload %s",
			state.UploadID, saved.UploadID, id)
	case saved == nil && role.cycle == cycleUnrecorded:
		// #1848 item 1: it read as an upload's, though a cycle of then saved
		// such a state too.
		why = fmt.Sprintf("upload %s's resume state, saved before v0.52.0, records no snapshot of the version it builds on "+
			"(upload %s) as it was when the upload started: `cargoship upload --incremental`, `cargoship sync` and a "+
			"`cargoship ghostship run` cycle saved none then, nor which of them started an upload", state.UploadID, id)
	case saved == nil && role.cycle == cycleUnknown:
		// #1910 review round 2: a cycle is recorded only since v0.52.0, so
		// one that isn't, but whose deletions show it, was saved before
		// then, when a cycle saved no snapshot.
		why = fmt.Sprintf("upload %s, started by %s, records no snapshot of the version it builds on (upload %s) as "+
			"it was when the cycle started: its resume state was saved before v0.52.0, when a cycle saved none",
			state.UploadID, cycleName(role.cycle), id)
	case saved == nil && role.cycle != "":
		// #1625 review: it blamed a state saved before v0.52.0. #1773: a
		// cycle saves its snapshot now; it said that one saves none. #1910
		// review round 2: a cycle recorded is one since v0.52.0.
		why = fmt.Sprintf("upload %s, started by %s, records no snapshot of the version it builds on (upload %s) as "+
			"it was when the cycle started (the cycle couldn't list that version or save the snapshot)",
			state.UploadID, cycleName(role.cycle), id)
	case saved == nil:
		// #1910 review round 2: an upload's, with a parent, records
		// --allow-mixed-roots, so it was saved since v0.52.0.
		why = fmt.Sprintf("upload %s's resume state records no snapshot of the version it builds on (upload %s) as it "+
			"was when the upload started (the upload couldn't list that version or save the snapshot)", state.UploadID, id)
	}
	if why != "" {
		// #1761 review round 3: it said a delete before then was seen, but
		// the data check below is skipped for a role that can't read the
		// version's manifest; what that check finds is said by it.
		_, _ = fmt.Fprintf(warn, "⚠️  %s, so a rewrite of it before this resume isn't seen; one from now until the "+
			"manifest is written is\n", why)
		p, err := incrementalParent(ctx, warn, client, state.Bucket, state.Prefix, id, role)
		if err != nil || p == nil {
			return p, err
		}
		store := syncManifestStore{s3: client, kms: readKMS, bucket: state.Bucket, prefix: state.Prefix}
		if err := checkIncrementalParentData(ctx, warn, p, role, local, storedVersion(store, id, state.EncryptManifest)); err != nil {
			return nil, err
		}
		// #1625 review: saved, so a resume interrupted too compares the
		// version with how this one found it. It started with none again.
		snap := p.parentSnapshot()
		snap.TakenByResume = true
		if err := resume.SaveParentSnapshot(state.UploadID, snap); err != nil {
			_, _ = fmt.Fprintf(warn, "⚠️  the snapshot of %s couldn't be saved (%v), so a resume after this one doesn't see a "+
				"change to it made before then\n", role.version(id), err)
		}
		return p, nil
	}
	if saved.TakenByResume {
		// #1625 review round 3: it compared without a word, as if the upload
		// had taken the snapshot when it started.
		// #1761 review round 3: it said a delete before that resume was
		// seen, a check this one doesn't run.
		_, _ = fmt.Fprintf(warn, "⚠️  upload %s's snapshot of the version it builds on (upload %s) was taken by an earlier "+
			"resume, not when the upload started, so a rewrite of it before that resume isn't seen; one since then "+
			"is\n", state.UploadID, id)
	}
	p := &syncParent{client: client, bucket: state.Bucket, prefix: state.Prefix, uploadID: id, objects: saved.Objects,
		warn: warn, version: role.version(id)}
	p.restoreUnlisted(saved)
	now, modified, sizes, err := uploadRootListingSized(ctx, client, state.Bucket, state.Prefix, id)
	switch {
	case isAccessDenied(err):
		_, _ = fmt.Fprint(warn, role.unlisted(id, err))
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("check %s: %w", role.version(id), err)
	}
	// #2081: on a store whose listings give no ETags, both listings give ""
	// for the version's manifest. A HEAD reads it again where the snapshot
	// holds an ETag of it, and its size is compared where it holds none.
	// #2101 review: so is the time it is listed as last modified, and a
	// store that lists ETags by now isn't taken for a rewrite.
	// #2111: and a store that lists no ETags by now, though it did then, isn't
	// either.
	err = p.headUnlisted(ctx, now)
	if err == nil {
		err = p.etagsDroppedSince(ctx, now)
	}
	if err != nil {
		return nil, &incrementalParentChangedError{role: role, at: checkedAtResumeStart,
			changed: &parentChangedError{uploadID: id, what: "couldn't be checked", err: &unshownUnchangedError{err}}}
	}
	p.etagsListedSince(now)
	untold := p.untoldUnlisted(now, sizes, modified)
	p.sizeHeadless(now, sizes)
	p.modifiedHeadless(now, modified)
	if changed := p.compare(now); changed != nil {
		return nil, incrementalParentError(role, changed)
	}
	p.tell(untold, modified)
	return p, nil
}

// parentSnapshot is p as resume.SaveParentSnapshot saves it (#1625): every
// object of the version by key and ETag, and of each final manifest the
// listing gave no ETag for, what p holds of it (#2081): the ETag a read
// checked by a HEAD (unlisted), or a HEAD after the listing (heads), gave,
// the size listed, the time listed as last modified (#2101 review), and why
// no HEAD gave one (headless). A resume compares its own listing with the
// snapshot, and on such a store that gives "" too.
func (p *syncParent) parentSnapshot() *resume.ParentSnapshot {
	snap := &resume.ParentSnapshot{UploadID: p.uploadID, Objects: p.objects}
	held := p.heldUnlisted()
	for _, k := range manifest.ManifestReadOrder(p.prefix, p.uploadID) {
		if listed, ok := p.objects[k]; !ok || listed != "" {
			continue
		}
		u := resume.UnlistedManifest{ETag: held[k], Headless: p.headless[k]}
		if size, sized := p.sizes[k]; sized {
			u.Size = &size
		}
		if at := p.modified[k]; !untimedListing(at) {
			u.Modified = &at
		}
		if snap.Unlisted == nil {
			snap.Unlisted = make(map[string]resume.UnlistedManifest)
		}
		snap.Unlisted[k] = u
	}
	return snap
}

// snapshotRecordsNone is why a resume can't tell a rewrite of a final
// manifest a snapshot holds with "" and records nothing else of, as an
// earlier v0.52.0 build saved it (#2081).
const snapshotRecordsNone = "the snapshot, saved by an earlier build, records no ETag, size or time of it"

// restoreUnlisted holds in p what saved, the snapshot p's objects are
// from, records of each final manifest its listing gave no ETag for (#2081,
// parentSnapshot): an ETag, which headUnlisted compares a HEAD with, at the
// resume and at the write, as heads; or else why there is none, as
// headless, and the size and the time listed, which sizeHeadless and
// modifiedHeadless compare a listing with (#2101 review). One saved holds
// with "" and records nothing of is headless, with no size or time.
func (p *syncParent) restoreUnlisted(saved *resume.ParentSnapshot) {
	for _, k := range manifest.ManifestReadOrder(p.prefix, p.uploadID) {
		if listed, ok := p.objects[k]; !ok || listed != "" {
			continue
		}
		u, recorded := saved.Unlisted[k]
		if u.Size != nil {
			if p.sizes == nil {
				p.sizes = make(map[string]int64)
			}
			p.sizes[k] = *u.Size
		}
		if u.Modified != nil {
			if p.modified == nil {
				p.modified = make(map[string]time.Time)
			}
			p.modified[k] = *u.Modified
		}
		if u.ETag != "" {
			if p.heads == nil {
				p.heads = make(map[string]string)
			}
			p.heads[k] = u.ETag
			continue
		}
		why := u.Headless
		switch {
		case !recorded:
			why = snapshotRecordsNone
		case why == "":
			why = "no read or HEAD of it gave an ETag when the snapshot was taken"
		}
		if p.headless == nil {
			p.headless = make(map[string]string)
		}
		p.headless[k] = why
	}
}

// untoldUnlisted returns, sorted, each final manifest of headless that now,
// a listing, gives no ETag for, or one etagsListedSince can't compare, and
// that neither sizes, the sizes it gave, show rewritten since the snapshot
// (#2081), being of the size the snapshot recorded or of none recorded, nor
// modified, the times it gave, can (#2101 review), as the listing or the
// snapshot gives none (untimedListing: a time at or before the Unix epoch,
// which a store lists every object at, is none). A manifest written over it
// of that size can't be told from it.
func (p *syncParent) untoldUnlisted(now map[string]string, sizes map[string]int64,
	modified map[string]time.Time) []string {
	var untold []string
	for _, k := range slices.Sorted(maps.Keys(p.headless)) {
		cur, ok := now[k]
		if !ok || cur != "" {
			continue
		}
		if was, sized := p.sizes[k]; sized && sizes[k] != was {
			continue
		}
		if !untimedListing(p.modified[k]) && !untimedListing(modified[k]) {
			continue // modifiedHeadless tells
		}
		untold = append(untold, k)
	}
	return untold
}

// tell warns, to p's warn, of each of untold, the final manifests of p's
// version that untoldUnlisted returned, by modified, the times the listing
// gave, unless told holds it, and holds it (#2111): a resume warns of them,
// and the check at the write of each the resume didn't, as it said nothing.
// A nil warn drops them.
func (p *syncParent) tell(untold []string, modified map[string]time.Time) {
	if p.warn == nil {
		return
	}
	for _, k := range untold {
		if p.told[k] {
			continue
		}
		if p.told == nil {
			p.told = make(map[string]bool)
		}
		p.told[k] = true
		_, _ = fmt.Fprint(p.warn, p.untoldWarning(k, p.version, modified))
	}
}

// untoldWarning is the warning that a rewrite of key, a final manifest of
// p's version untoldUnlisted returned, isn't seen (#2081), by modified, the
// times the listing at the resume or the write gave. version names p's
// version.
func (p *syncParent) untoldWarning(key, version string, modified map[string]time.Time) string {
	var untimed string
	switch {
	case p.headless[key] == snapshotRecordsNone: // it says so
	case untimedListing(modified[key]):
		untimed = ", nor does the store's listing give a time it was last modified"
	case untimedListing(p.modified[key]):
		untimed = ", nor does the snapshot record a time it was last modified"
	}
	// #2101 review: "…since the snapshot of it was taken, can't be told"
	// read as if a size were left out.
	what := "a manifest written over it since then"
	if _, sized := p.sizes[key]; sized {
		what = "a manifest of the size it had then, written over it since,"
	}
	return fmt.Sprintf("⚠️  the snapshot of %s holds no ETag of s3://%s/%s, its manifest: the store's listing gave "+
		"none, and %s%s, so %s can't be told from it. S3 lists an ETag for every object: an endpoint in front of it "+
		"that drops them, as a proxy or an S3-compatible store may, has to pass them on, or the role has to be let "+
		"read the version's manifest\n", version, p.bucket, key, p.headless[key], untimed, what)
}

// versionCheck is the check that no other upload holds the version number
// of the dataset state's resumed upload records, or a later one (#1625): one
// stored while the upload waited, or while the resume runs. It runs before
// the resume uploads anything (before), and again just before its manifest
// is written (atWrite). The resumed pipeline takes the number from the
// upload's partial manifest, so it can't be numbered again, and a resume
// would give the dataset two versions with one number, a fork. The
// destination's versions are read with readKMS.
type versionCheck struct {
	client  *s3.Client
	readKMS *kms.Client
	state   *resume.UploadState
	role    parentRole // the resume's
	warn    io.Writer
	// unreadable are the upload IDs of the manifests the check before the
	// resume couldn't read, and undetermined those whose dataset a check
	// couldn't determine; each was warned of.
	unreadable, undetermined map[string]bool
}

// before is the check before the resume uploads anything. Versions that
// can't be read, or a listing that fails, get a warning, and the resume goes
// on: the check at the manifest's write runs again. A version the format
// floor refuses refuses the resume (floorRefusal, #3166 review round 11).
// #1759 review round 4: a
// listing that is denied refuses the resume with a *versionUnlistedError,
// before it uploads anything. It was a warning, and the check at the write,
// denied too, refused the version after the rest was uploaded, on every run.
func (c *versionCheck) before(ctx context.Context) error { return c.run(ctx, false) }

// atWrite is the check just before the manifest is written. #1625 review
// round 3: what it couldn't list or read went to io.Discard, and the write
// went ahead unchecked. A list that fails, or a manifest it can't read that
// the check before could, now refuses the write with a
// *versionUncheckedError, which keeps what the upload stored and its state,
// as the parent's check does when it can't run. A manifest whose dataset it
// can't determine gets the warning the check before gives one, unless that
// one was warned of. #1759 review round 4: a version that holds the number,
// among those it could read, refuses the write as taken first.
func (c *versionCheck) atWrite(ctx context.Context) error { return c.run(ctx, true) }

func (c *versionCheck) run(ctx context.Context, atWrite bool) error {
	s := c.state.Settings
	if s == nil || s.DatasetID == "" || s.VersionOrdinal <= 1 {
		return nil
	}
	all, err := manifest.ListAllManifestsWithDecryption(ctx, c.client, syncManifestStore{kms: c.readKMS}.kmsClient(),
		c.state.Bucket, c.state.Prefix)
	var unreadable *manifest.UnreadableManifestsError
	switch {
	case errors.As(err, &unreadable):
		// #3166 review round 11: one the format floor refuses refuses the
		// resume, before it uploads anything, as a floor refusal is; it was
		// a warning, and the check at the write passed it as warned of.
		if err := c.floorRefusal(unreadable.Manifests); err != nil && !atWrite {
			return err
		}
		// The rest were read; one of these could hold the number.
		if !atWrite {
			for _, u := range unreadable.Manifests {
				c.unreadable[u.UploadID] = true
			}
			_, _ = fmt.Fprintf(c.warn, "⚠️  %d manifest(s) under the destination can't be read, so one of them could already be "+
				"version %d of the dataset, the number upload %s resumes as: %v\n", len(unreadable.Manifests), s.VersionOrdinal,
				c.state.UploadID, err)
		}
	case err != nil && atWrite:
		return c.unchecked("the destination's versions can't be listed", err)
	case err != nil && isAccessDenied(err):
		return &versionUnlistedError{uploadID: c.state.UploadID, datasetID: s.DatasetID, ordinal: s.VersionOrdinal,
			bucket: c.state.Bucket, prefix: c.state.Prefix, err: err, role: c.role}
	case err != nil:
		// #1759 review round 4: it said the number went unchecked.
		_, _ = fmt.Fprintf(c.warn, "⚠️  the destination's versions can't be listed (%v), so the version number upload %s resumes "+
			"as (version %d of its dataset) isn't checked before the resume uploads. It is checked again just before the "+
			"manifest is written, and the version isn't recorded then if they still can't be listed\n", err,
			c.state.UploadID, s.VersionOrdinal)
		return nil
	}
	// #1759 review round 4: a number another upload holds is said before a
	// manifest that couldn't be read, which only might.
	if taken := takenVersion(ctx, c.warn, all, s.DatasetID, s.VersionOrdinal, c.state.UploadID, c.undetermined); taken != nil {
		return &versionTakenError{uploadID: c.state.UploadID, datasetID: s.DatasetID, ordinal: s.VersionOrdinal, taken: taken,
			cycle: cycleOf(c.state)}
	}
	if unreadable != nil && atWrite {
		for _, u := range unreadable.Manifests {
			if !c.unreadable[u.UploadID] {
				return c.unchecked("a manifest under the destination can't be read, and could hold it", err)
			}
		}
	}
	return nil
}

// floorRefusal is the refusal of the resume when a manifest of unread, those
// under the destination that couldn't be read, is one the format floor
// refuses, other than the resumed upload's own and the version it builds
// on, which its own checks judge (#3166 review round 11): it could already
// be the version the upload resumes as. nil when none is.
func (c *versionCheck) floorRefusal(unread []manifest.UnreadableManifest) error {
	s := c.state.Settings
	others := slices.DeleteFunc(slices.Clone(unread), func(u manifest.UnreadableManifest) bool {
		return u.UploadID == c.state.UploadID || u.UploadID == s.PreviousUploadID
	})
	return floorUnreadRefusal(func(n int) string {
		return fmt.Sprintf("resume refused: %d manifest(s) under the destination can't be read, so one of them could "+
			"already be version %d of dataset %s, the number upload %s resumes as. Nothing was stored", n,
			s.VersionOrdinal, s.DatasetID, c.state.UploadID)
	}, others, "you resume upload "+c.state.UploadID+" again")
}

// unchecked is the refusal of the manifest's write when the number couldn't
// be checked (why, err).
func (c *versionCheck) unchecked(why string, err error) error {
	s := c.state.Settings
	return &versionUncheckedError{uploadID: c.state.UploadID, datasetID: s.DatasetID, ordinal: s.VersionOrdinal,
		why: why, err: err, role: c.role}
}

// versionUncheckedError is a resume whose version number couldn't be checked
// just before its manifest was written (#1625 review round 3). Another upload
// may hold the number, so the manifest isn't written. Nothing shows the
// resume can't complete, so nothing is deleted and the local state is kept.
type versionUncheckedError struct {
	uploadID, datasetID string
	ordinal             int
	why                 string
	err                 error
	role                parentRole
}

// Error says what couldn't be checked, and what to run again.
func (e *versionUncheckedError) Error() string {
	return fmt.Sprintf("the version number upload %s resumes as (version %d of dataset %s) couldn't be checked just before "+
		"its manifest was written: %s (%v). Another upload may hold it, so the version was not recorded. %s",
		e.uploadID, e.ordinal, e.datasetID, e.why, e.err, e.role.retry())
}

// Unwrap returns what failed.
func (e *versionUncheckedError) Unwrap() error { return e.err }

// versionUnlistedError is a resume refused before it uploads anything: the
// listing of the destination's versions, which its version number is checked
// against, is denied (#1759 review round 4). The check just before the
// manifest is written would be denied too, and refuse the version after the
// rest was uploaded, on every run. Nothing shows the resume can't complete,
// so nothing is deleted and the local state is kept.
type versionUnlistedError struct {
	uploadID, datasetID string
	bucket, prefix      string
	ordinal             int
	err                 error
	role                parentRole
}

// Error names the permission the check needs, and what to run again.
func (e *versionUnlistedError) Error() string {
	return fmt.Sprintf("the version number upload %s resumes as (version %d of dataset %s) can't be checked: listing the "+
		"destination's versions is denied (%v). The check lists s3://%s/%s, and needs s3:ListBucket on it, so nothing "+
		"was uploaded: grant it, then resume. %s", e.uploadID, e.ordinal, e.datasetID, e.err, e.bucket,
		manifest.UploadsPrefix(e.prefix), e.role.retry())
}

// Unwrap returns the denial.
func (e *versionUnlistedError) Unwrap() error { return e.err }

// numberUnchecked returns the *versionUncheckedError among errs, the failures
// of a resumed run, when the check just before its manifest was written
// couldn't run; nil otherwise.
func numberUnchecked(errs []error) error {
	var unchecked *versionUncheckedError
	for _, err := range errs {
		if errors.As(err, &unchecked) {
			return unchecked
		}
	}
	return nil
}

// cycleUnknown is cycleOf a cycle's state saved before the cycle was
// recorded, which can't tell `cargoship sync` from a ghostship agent.
const cycleUnknown = "unknown"

// cycleUnrecorded is cycleOf a state saved before v0.52.0 that builds on a
// version and records no deletions (#1848 item 1): `upload --incremental`,
// `cargoship sync` and a ghostship agent's cycle each saved such a state
// then, and none recorded which it was.
const cycleUnrecorded = "unrecorded"

// cycleOf returns the command whose cycle state's upload is (#1625 review):
// the one the state records (resume.CycleSync, resume.CycleGhostship), or,
// for a state saved before that was recorded, cycleUnknown when it records
// deletions, which only a cycle records (resumeIncremental); "" for an
// upload's. #1848 item 1: a state that builds on a version and records
// neither a cycle nor --allow-mixed-roots, which every `upload
// --incremental` records since v0.52.0 (#1827), was saved before then, by an
// upload or a cycle: cycleUnrecorded. A v0.51 cycle that deleted nothing read
// as an upload's. #1910 review round 2: so did a full version of a dataset
// past its first, which builds on no version: a cycle of then saved it, by
// `sync --force` or a ghostship full re-upload, since an upload numbers a
// version only on a parent; cycleUnknown. Any other state that builds on no
// version is an upload's.
func cycleOf(state *resume.UploadState) string {
	s := state.Settings
	switch {
	case s == nil:
		return ""
	case s.Cycle != "":
		return s.Cycle
	case len(s.DeletedPaths) > 0:
		return cycleUnknown
	case s.PreviousUploadID != "" && s.AllowMixedRoots == nil:
		return cycleUnrecorded
	case s.PreviousUploadID == "" && s.DatasetID != "" && s.VersionOrdinal > 1:
		return cycleUnknown
	}
	return ""
}

// cycleName names the command whose cycle c is, for a message.
func cycleName(c string) string {
	switch c {
	case resume.CycleSync:
		return "`cargoship sync`"
	case resume.CycleGhostship:
		return "a `cargoship ghostship run` cycle"
	}
	return "`cargoship sync` or a `cargoship ghostship run` cycle"
}

// versionTakenError is a resume refused because another upload is already
// the version of the dataset the resumed upload would be, or a later one
// (#1625). It is a usage error.
type versionTakenError struct {
	uploadID, datasetID string
	ordinal             int
	taken               *manifest.Manifest
	cycle               string // the command whose cycle the upload is (cycleOf)
}

// Error names the upload that holds the number, and the way on.
func (e *versionTakenError) Error() string {
	return fmt.Sprintf("usage error: upload %s would be version %d of dataset %s, and upload %s is already version %d of it, "+
		"so the dataset would hold two versions with one number. %s", e.uploadID, e.ordinal, e.datasetID,
		e.taken.UploadID, e.taken.VersionOrdinal, parentRole{resumed: e.uploadID, cycle: e.cycle}.remedy())
}

// Unwrap returns ErrUsage, so the refusal exits 2.
func (e *versionTakenError) Unwrap() error { return ErrUsage }

// numberTaken returns the *versionTakenError among errs, the failures of a
// resumed run, when the check just before its manifest was written refused
// it; nil otherwise.
func numberTaken(errs []error) error {
	var taken *versionTakenError
	for _, err := range errs {
		if errors.As(err, &taken) {
			return taken
		}
	}
	return nil
}

// takenVersion returns the newest of all, other than upload self, that is
// version ordinal or a later one of dataset datasetID; nil if none is. A
// manifest whose dataset can't be determined (a legacy chain with a missing
// ancestor) is taken as its own dataset's, as manifest.NextVersion takes it
// when it numbers a version, and warn says so (#1625 review: it was passed
// over without a word), once: warned, if not nil, holds the upload IDs it was
// said of.
func takenVersion(ctx context.Context, warn io.Writer, all []*manifest.Manifest, datasetID string, ordinal int, self string,
	warned map[string]bool) *manifest.Manifest {
	byID := make(map[string]*manifest.Manifest, len(all))
	for _, m := range all {
		byID[m.UploadID] = m
	}
	fetch := func(_ context.Context, id string) (*manifest.Manifest, error) {
		if m, found := byID[id]; found {
			return m, nil
		}
		return nil, fmt.Errorf("manifest %s is not among those listed", id)
	}
	var taken *manifest.Manifest
	for _, m := range all {
		if m.UploadID == self || m.VersionOrdinal < ordinal || (taken != nil && m.VersionOrdinal <= taken.VersionOrdinal) {
			continue
		}
		id, err := manifest.DatasetIDOf(ctx, m, fetch)
		if err != nil {
			if !warned[m.UploadID] {
				_, _ = fmt.Fprintf(warn, "⚠️  upload %s, version %d of a dataset, is taken as its own dataset's: its dataset can't be "+
					"determined (%v). If it is a version of dataset %s, upload %s repeats a number\n", m.UploadID, m.VersionOrdinal,
					err, datasetID, self)
			}
			if warned != nil {
				warned[m.UploadID] = true
			}
			id = m.UploadID
		}
		if id == datasetID {
			taken = m
		}
	}
	return taken
}

// newResumePipeline is how `cargoship resume` sets up the resume's pipeline:
// pipeline.NewPipeline, which a test swaps to refuse it (#2100 review).
var newResumePipeline = pipeline.NewPipeline

// displayUploadInfo displays formatted information about an upload state
// newResumePipelineConfig rebuilds a pipeline config from a saved UploadState in
// resume mode (#119). It reuses the prior run's UploadID as both UploadID and
// ResumeUploadID, so the pipeline downloads that upload's S3 partial manifest
// (#157) and skips every chunk already marked UploadedAt — transferring only the
// remainder. Extracted so the resume wiring is unit-testable (the cobra RunE
// closure is not). #1011: the upload's recorded settings (per-file checksums,
// frame size, compression and shard settings, exclusions, change set, dataset
// chain, writer, project, dedup, auto-tier) are restored with
// pipeline.ApplyUploadSettings; a state saved before they were recorded gets the
// upload command's defaults. warn gets its warning that a recorded frame size
// below the minimum resumes at the default (#2100): the run's, or io.Discard
// for a config built only to plan, so the resume warns once.
func newResumePipelineConfig(state *resume.UploadState, s3Client *s3.Client, kmsClient *kms.Client, warn io.Writer) *pipeline.PipelineConfig {
	shardCount := state.ShardCount
	if shardCount <= 0 {
		shardCount = 8
	}
	// #1038: the archive defaults every upload command shares;
	// ApplyUploadSettings below restores the interrupted upload's own. Cleanup on
	// failure stays off for a resume, as before.
	cfg := pipeline.DefaultUploadConfig()
	cfg.ScannerWorkers = 2
	cfg.ArchiverWorkers = 4
	cfg.UploaderWorkers = 4

	cfg.S3Bucket = state.Bucket
	cfg.S3Prefix = state.Prefix
	cfg.S3Region = state.Region
	cfg.S3StorageClass = state.StorageClass
	cfg.KMSKeyID = state.KMSKeyID // #946: S3SSEKMSKeyId was never read
	// #913: resumed uploads kept the data key but dropped manifest encryption,
	// so an --encrypt-manifest upload resumed into a plaintext manifest.
	cfg.EncryptManifest = state.EncryptManifest

	cfg.S3Client = s3Client
	cfg.SourcePath = state.SourceDir

	cfg.ShardCount = shardCount
	// #904: the interrupted run's chunk size, so the re-scan groups files the
	// same way and matching chunks can be skipped (0 = adaptive, as before).
	// #1492: only when the run applied it. A state saved before v0.51.0
	// records create upload's --chunk-size-mb (200 by default), which nothing
	// read, so that run was adaptive and its resume must be too.
	if state.ChunkSizeFixed {
		cfg.ForceChunkSizeMB = state.ChunkSizeMB
	}
	cfg.ArchiveBufferSize = 100
	cfg.EnablePartialManifest = true

	// #119: resume the prior upload — reuse its ID so the #157 partial-manifest
	// skip machinery kicks in for chunks already uploaded.
	cfg.UploadID = state.UploadID
	cfg.ResumeMode = true
	cfg.ResumeUploadID = state.UploadID

	// #1037: an --encrypt-manifest upload never uses direct mode, which names
	// objects after files; its resume doesn't either.
	if state.EncryptManifest {
		pipeline.RequireChunkedUpload(cfg)
	}

	if kmsClient != nil {
		cfg.KMSClient = kmsClient // a nil *kms.Client in the interface would look configured
	}
	pipeline.ApplyUploadSettings(cfg, state.Settings, warn)
	// #1825: the access times the first run tiered its files by.
	pipeline.KeepRecordedAccesses(cfg.TierSelector, state)
	return cfg
}

// keepResumedState saves st, the state of the upload a resume has just
// loaded, so its last save is the resume's start (#1924 review round 3). A
// ghostship agent leaves alone a failed cycle's state saved within
// retireQuietPeriod. A resume saves its state next only at its pipeline's
// first stored chunk or 30-second tick, after its checks, its budget gate and
// the download of its partial manifest, so an agent cycle that completed in
// between removed the state, and its parent snapshot, under the resume. A
// save that fails is a warning on w, as the pipeline's are.
//
// #1924 review round 4 (L2): a state that is gone by now is refused, not
// saved back. `upload`'s "Resume?" prompt is open before this, and an agent
// that retired the state meanwhile removed its snapshot with it, so a yes
// saved the state back without its snapshot.
func keepResumedState(w io.Writer, st *resume.UploadState) error {
	if !resume.StateExists(st.UploadID) {
		return fmt.Errorf("the local resume state of upload %s was removed after this run read it, as a ghostship agent "+
			"removes a failed cycle's state, with the snapshot of the version it builds on, once a later cycle of its "+
			"watch path completes (#1907). Resuming it would save the state again without that snapshot. Stop the "+
			"agent, and start the upload again", st.UploadID)
	}
	// #3166 review round 4: nor one the format floor refuses by now, nor one
	// whose parent snapshot it refuses, which the resume reads
	// (resumedParent), before this, its first write: the resume warned of
	// the snapshot as one it couldn't read, and saved a new one over it.
	if _, err := resume.LoadState(st.UploadID); floor.Refused(err) {
		return fmt.Errorf("can't resume upload %s: %w", st.UploadID, resume.FloorRefusal(st.UploadID, err))
	}
	if _, err := resume.LoadParentSnapshot(st.UploadID); floor.Refused(err) {
		return fmt.Errorf("can't resume upload %s: %w", st.UploadID, resume.ParentSnapshotFloorRefusal(st.UploadID, err))
	}
	if err := resume.SaveState(st); err != nil {
		_, _ = fmt.Fprintf(w, "⚠️  Warning: could not save upload %s's resume state as the resume starts: %v\n",
			st.UploadID, err)
	}
	return nil
}

func displayUploadInfo(state *resume.UploadState) {
	// Progress percentage
	progress := state.Progress()
	progressBar := makeProgressBar(progress, 40)

	termsafe.Printf("   📂 Source:       %s\n", state.SourceDir)
	termsafe.Printf("   🪣 Destination:  s3://%s/%s\n", state.Bucket, state.Prefix)
	if state.Region != "" {
		termsafe.Printf("   🌍 Region:       %s\n", state.Region)
	}
	termsafe.Printf("   📊 Progress:     %s (%.1f%%)\n", progressBar, progress)

	if state.TotalFiles > 0 {
		termsafe.Printf("   📄 Files:        %d / %d completed\n",
			state.CompletedFiles, state.TotalFiles)
	}
	if state.TotalBytes > 0 {
		termsafe.Printf("   💾 Data:         %s / %s\n",
			humanize.Bytes(uint64(state.CompletedBytes)),
			humanize.Bytes(uint64(state.TotalBytes)))
	}

	termsafe.Printf("   ⏰ Started:      %s (%s)\n", // #1254: humanize.Time says "ago"
		state.StartTime.Format("2006-01-02 15:04:05"),
		humanize.Time(state.StartTime))

	termsafe.Printf("   💾 Last saved:   %s\n",
		humanize.Time(state.LastSave))

	// Configuration details
	if state.StorageClass != "" {
		termsafe.Printf("   📦 Storage:      %s\n", state.StorageClass)
	}
	if state.KMSKeyID != "" {
		termsafe.Printf("   🔐 Encryption:   KMS (key: %s)\n", truncateKey(state.KMSKeyID)) // [:20] panicked on a short alias
	}
	if state.ShardCount > 0 {
		termsafe.Printf("   🎯 Shards:       %d\n", state.ShardCount)
	}

	// Status
	switch {
	case state.IsComplete():
		termsafe.Printf("   ✅ Status:       Complete\n")
	case state.AllFilesStored():
		// #1438: interrupted before its final manifest.
		termsafe.Printf("   🔄 Status:       Every file stored; resume writes the final manifest\n")
	default:
		termsafe.Printf("   🔄 Status:       In Progress\n")
	}
}

// resumedUploadBytes is the size a completed resume records in the budget:
// the whole upload's, since the interrupted run recorded nothing (#991,
// #1438). A resumed run's own result counts only the chunks it sent. It is
// what the upload's objects hold, as an uninterrupted run records it: each
// stored file entry's size, once. #1837: it was the final manifest's
// TotalBytes, which counts every file an --enable-dedup upload recorded as a
// duplicate of another, though no object holds it again. Without a manifest
// it is fallback. #1856: a manifest that lists no file holds nothing, so it
// is 0. It was fallback whenever TotalBytes, a figure it no longer reads, was
// 0, and `cargoship resume`'s fallback is the interrupted run's scan.
func resumedUploadBytes(m *manifest.Manifest, fallback int64) int64 {
	if m == nil {
		return fallback
	}
	var stored int64
	for _, f := range m.Files {
		if !f.IsDuplicate {
			stored += f.Size
		}
	}
	return stored
}

// resumeRecordedBytes is resumedUploadBytes for a resume whose run returned
// result, with the bytes of what it left out of its manifest and couldn't
// delete (Result.Undeleted, #1959): those objects stay billed, so the budget
// errs high rather than low.
func resumeRecordedBytes(m *manifest.Manifest, result *pipeline.Result, fallback int64) int64 {
	n := resumedUploadBytes(m, fallback)
	if result != nil {
		n += result.Undeleted.Bytes
	}
	return n
}

// refuseNonCanonicalState refuses the resume of state when the prefix it
// records isn't canonical (pipeline.RefuseNonCanonicalPrefix, #3167): a
// resume keys the upload's objects under the prefix as recorded, where no
// reader looks for them. It comes before the resume writes anything, the
// state included.
func refuseNonCanonicalState(state *resume.UploadState) error {
	recorded := &manifest.Manifest{UploadID: state.UploadID, SourcePath: state.SourceDir, Bucket: state.Bucket,
		Prefix: state.Prefix}
	return pipeline.RefuseNonCanonicalPrefix(recorded, state.Bucket, "its local resume state")
}

// refuseBucketless refuses state when it names no bucket (#3018 review,
// round 5). Every state an upload saves records its bucket (#119), so only
// a damaged or edited one names none, and it can't say where the upload is
// stored, which its resume would store the rest beside. Its gate would
// record no location, so it would count the reservation the upload's run
// left where the upload is stored beside its own, as it no longer replaces
// one at a location it doesn't record, and its first write to S3 would go
// to no bucket.
func refuseBucketless(state *resume.UploadState) error {
	if state.Bucket != "" {
		return nil
	}
	return fmt.Errorf("refusing to resume upload %s: its local resume state names no bucket, so it can't say where the "+
		"upload is stored; the state is damaged, or was edited. If its run left a budget reservation, `cargoship budget "+
		"status` shows where that one records the upload is stored, and its ways on", termsafe.Line(state.UploadID))
}

// resumeGateLoad is the load the budget gate prices a resume of state on
// (#991): the bytes left to upload. The files left are one object each when
// the upload stores them directly (#1294; the plan needs no clients), and
// otherwise carry the archive's allowance (resumeMembers, #1970). The state
// restores --auto-tier, so the rest can land in any class it reaches, priced
// at the dearest as upload's is (#1607, #1443).
//
// #2097 review, Q4: what is left is what the state counts, or, for a source
// that has grown since the interruption, what a scan of it finds beyond
// what the state says is stored, whichever is more, in files and bytes
// alike. The scan counts only what the resumed run uploads, with its
// state's exclusions and include list (gateScan, #2097 re-review). A scan
// that fails leaves the state's counts. The archive's frames are the size
// the state recorded (L2), which the resume runs with.
//
// #2199: and what the interrupted runs stored (CompletedBytes), which no
// record counts: the resume records the whole upload, so the gate counts
// that part too (budgetLoad.stored), in the volume quota, and in a cost
// budget's window from the state's StartTime, as the record books it. Its
// files are counted as the rest are, at the most. Gated on what is left
// alone, the part already stored was booked without ever being checked
// against the budget.
//
// #2275: neither part knows its files' small objects (budgetLoad.small), so
// each is priced on its objects' average size, which bills a mix of small
// and large files low in a class with a 128 KB minimum. That average is the
// best figure there is.
//   - The state counts the files the stopped runs stored, and their bytes,
//     but not which ones.
//   - The scan's sizes are the source's now. They don't say how its files
//     divide between the parts, and for a source that changed since the
//     stop they aren't what was stored.
//   - A bound for part of a set that errs high (SmallObjects.Bound) needs
//     each part priced as part of the scan's set, but the gate prices them
//     as two uploads, each its own set (cost.NewUpload), and the parts can
//     count more than the scan holds.
//
// upload --resume's and create upload --resume's gate (resumedLoad) is the
// same.
func resumeGateLoad(ctx context.Context, state *resume.UploadState) budgetLoad {
	cfg := newResumePipelineConfig(state, nil, nil, io.Discard)
	left := max(state.TotalFiles-state.CompletedFiles, 0)
	leftBytes := max(state.TotalBytes-state.CompletedBytes, 0)
	files, scanErr := gateScan(state.SourceDir, cfg)
	if scanErr == nil {
		var scanned int64
		for _, f := range files {
			scanned += f.Size
		}
		left = max(left, int64(len(files))-state.CompletedFiles)
		leftBytes = max(leftBytes, scanned-state.CompletedBytes)
	}
	direct := gateObjects(ctx, cfg, state.SourceDir, 1) > 0
	part := func(bytes, n int64) budgetLoad {
		l := budgetLoad{sizeGB: float64(bytes) / (1 << 30), classes: autoTierClasses(cfg.TierSelector)}
		if direct {
			l.objects = n
		}
		if l.objects == 0 {
			l.members = resumeMembers(state.SourceDir, files, scanErr, n)
			l.members.FrameSize = cfg.FrameSize
		}
		return l
	}
	load := part(leftBytes, left)
	load.uploadID = state.UploadID // #2880: it replaces the reservation of the run it resumes
	// #3018: and its reservation names where the upload is stored. Round 5:
	// a state that names no bucket is refused before the gate
	// (refuseBucketless); this keeps a caller that skips that from naming
	// a location with no bucket.
	if state.Bucket != "" {
		load.location = cost.UploadLocation(state.Bucket, state.Prefix)
	}
	if done := max(state.CompletedBytes, 0); done > 0 {
		stored := part(done, max(state.CompletedFiles, 0))
		stored.since = state.StartTime
		load.stored = &stored
	}
	return load
}

// gateScan scans root, a resume's source, for the files the resumed run
// uploads, as cfg restores its upload's settings: none an exclusion matches
// (manifest.ScanLocalFilesExcluding, which the scanner agrees with, #716),
// and, when the upload has an include list, only the files it names, by
// their path relative to root, as pipeline.ScannerStage.shouldInclude keeps
// them (#148). An interrupted --incremental run's include list is its
// changed files: #2097's re-review found the scan pricing the whole tree for
// them, 2 TB for a 5 GB change, which the cost check and the volume quota
// both refused.
func gateScan(root string, cfg *pipeline.PipelineConfig) ([]manifest.FileInfo, error) {
	files, err := manifest.ScanLocalFilesExcluding(root, cfg.ExcludePatterns)
	if err != nil || len(cfg.IncludeOnlyFiles) == 0 {
		return files, err
	}
	include := make(map[string]bool, len(cfg.IncludeOnlyFiles))
	for _, rel := range cfg.IncludeOnlyFiles {
		include[rel] = true
	}
	return slices.DeleteFunc(files, func(f manifest.FileInfo) bool { return !include[f.Path] }), nil
}

// resumeMembers is the ArchiveMembers the budget gate prices a resume's
// files left, left of them under root, its source, with (#1970): files, a
// scan of root, or scanErr, why it failed. The state names none of the files
// left, so each is counted at the most, with the longest name the scan
// finds, or, when root can't be scanned, the longest a path can be
// (pipeline.UnknownMemberName). A scan that fails doesn't refuse: the run
// says what it can't read, as it did.
func resumeMembers(root string, files []manifest.FileInfo, scanErr error, left int64) pipeline.ArchiveMembers {
	m := pipeline.ArchiveMembers{Files: left, LongestName: pipeline.UnknownMemberName}
	if scanErr == nil {
		m.LongestName = pipeline.ArchiveMembersOf(root, files).LongestName
	}
	return m
}

// resumeRecordedStored is what S3 stores of the upload a resume completed,
// which its storage is priced on (#1702): what its final manifest m names
// (manifest.UploadStoredBytes), with what S3 stores of what the resume left
// out of m and couldn't delete (Result.Undeleted). It is 0, not known, when
// either isn't known, an estimate (#2094 review), so the budget prices the
// upload on its raw bytes, which reconcile measures. fallback is for no
// manifest.
func resumeRecordedStored(m *manifest.Manifest, result *pipeline.Result, fallback int64) int64 {
	if m == nil {
		return fallback
	}
	n := manifest.UploadStoredBytes(m)
	if n <= 0 {
		return 0
	}
	if result != nil {
		if result.Undeleted.Estimated {
			return 0
		}
		n += result.Undeleted.Stored
	}
	return n
}

// makeProgressBar creates a text-based progress bar
func makeProgressBar(percent float64, width int) string {
	filled := int(percent * float64(width) / 100)
	if filled > width {
		filled = width
	}
	if filled < 0 {
		filled = 0
	}

	bar := "["
	for i := 0; i < width; i++ {
		if i < filled {
			bar += "="
		} else if i == filled {
			bar += ">"
		} else {
			bar += " "
		}
	}
	bar += "]"

	return bar
}

// cleanCompletedStates removes state files for completed uploads, and writes
// a warning on warn for each it skipped or couldn't remove (#1906: on
// os.Stderr, and on stdout). When it couldn't remove one, it returns the
// number it removed and an error that matches resume.ErrNotRemoved (#2319).
// A state the format floor refused is left, and named in the error
// (refuseFloorStates, #3166).
//
// #3159: each under the lock of its upload's runs, which it releases once
// done, which removes the lock file; one a run under this state directory holds keeps
// the state and the lock file, and warn says so, as does one it can't take,
// which fails the clean too (cleanLocks). Review, round 2: each the
// listing found completed is judged completed again on a read made holding
// its lock (cleanLocks.fresh, with lock).
func cleanCompletedStates(warn io.Writer, lock cleanLocker) (int, error) {
	states, skipped, err := resume.ListStates()
	if err != nil {
		return 0, err
	}
	refused := refuseFloorStates(warn, skipped) // #3166 review round 2

	count, failed := 0, 0
	var kept []error // #3166 review round 4: a later release's orphaned snapshot, which the clean keeps, and names
	locks := cleanLocks{lock: lock}
	defer locks.release()
	for _, state := range states {
		if state.IsComplete() && locks.fresh(warn, state.UploadID, (*resume.UploadState).IsComplete) != nil {
			if err := resume.DeleteState(state.UploadID); err != nil {
				_, _ = fmt.Fprintf(warn, "⚠️  Warning: Failed to delete state %s: %v\n", state.UploadID, err)
				failed++
				continue
			}
			count++
		}
	}
	// #1625: and the parent snapshots no state is left for. A day old, since a
	// running upload saves its state only once its first chunk is stored.
	if _, err := resume.CleanupOrphanedParentSnapshots(24 * time.Hour); err != nil {
		// #1936 review: a line for each snapshot it couldn't remove.
		for _, e := range joinedErrors(err) {
			if errors.Is(e, floor.ErrNewer) {
				kept = append(kept, e)
				continue
			}
			_, _ = fmt.Fprintf(warn, "⚠️  Warning: %v\n", e)
			failed++
		}
	}

	return count, floor.Join(resume.NotRemovedError(failed+locks.failed), refused, locks.refusals(),
		floor.Join(kept...)) // #2319; #3166 review round 8: each way on once
}

// warnSkippedStates writes a warning line on w for each state file
// resume.ListStates skipped, once for the command's one listing (#1906).
func warnSkippedStates(w io.Writer, skipped []resume.SkippedState) {
	for _, s := range skipped {
		_, _ = fmt.Fprintf(w, "⚠️  Warning: %s\n", s)
	}
}

// refuseFloorStates is warnSkippedStates of the states in skipped but the
// ones the format floor refused (#3166), and returns the refusal of those,
// each named with its file and the way on from it (resume.FloorRefusal), or
// nil for none. #3166 review round 2: `resume list` and the `resume clean`
// forms but `clean <id>` warned of those too, and exited 0. Round 3: the way
// on from one a later release saved is to upgrade, not to remove it.
func refuseFloorStates(w io.Writer, skipped []resume.SkippedState) error {
	var refused []error
	for _, s := range skipped {
		if r := resume.FloorRefusal(s.UploadID, s.Err); r != nil {
			refused = append(refused, r)
			continue
		}
		_, _ = fmt.Fprintf(w, "⚠️  Warning: %s\n", s)
	}
	return floor.Join(refused...) // #3166 review round 8: each way on once
}

// joinedErrors returns the errors err joins (errors.Join), or err alone.
func joinedErrors(err error) []error {
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		return j.Unwrap()
	}
	return []error{err}
}

// truncateKey shortens a KMS key ID or ARN for display.
func truncateKey(k string) string {
	if len(k) <= 20 {
		return k
	}
	return k[:20] + "..."
}
