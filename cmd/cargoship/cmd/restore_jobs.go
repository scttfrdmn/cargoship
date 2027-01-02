package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	s3pkg "github.com/scttfrdmn/cargoship/pkg/aws/s3"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// newRestoreJobsCmd returns the 'restore jobs' subcommand group (Issue #202).
func newRestoreJobsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "jobs",
		Short: "Manage queued Glacier restore jobs",
		Long: `List, check, download, and clean restore jobs created when Glacier/Deep Archive
objects need time to be retrieved before they can be downloaded.

When 'cargoship restore' requests a Glacier restore without --wait, it saves a
job to $XDG_DATA_HOME/cargoship/restore-jobs/ (~/.cargoship/restore-jobs/ when
XDG_DATA_HOME is unset) and prints a job ID. Use these subcommands to track the
job and trigger the download once the objects are ready.`,
	}
	cmd.AddCommand(
		newRestoreJobsListCmd(),
		newRestoreJobsCheckCmd(),
		newRestoreJobsDownloadCmd(),
		newRestoreJobsCleanCmd(),
	)
	return cmd
}

// newRestoreJobsListCmd lists all saved restore jobs.
func newRestoreJobsListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Args:  cobra.NoArgs,
		Short: "List all restore jobs",
		RunE: func(cmd *cobra.Command, _ []string) error {
			store, err := restore.NewDefaultStore()
			if err != nil {
				return err
			}
			warnStrandedJobs() // #3170
			// #3006: a job file it can't read is listed, and fails the
			// list. It was dropped without a word, with exit 0.
			jobs, err := store.List()
			var unreadable *restore.UnreadableJobsError
			if err != nil && !errors.As(err, &unreadable) {
				return err
			}
			if len(jobs) == 0 && unreadable == nil {
				termsafe.Println("No restore jobs found.")
				return nil
			}
			termsafe.Printf("%-18s  %-16s  %-10s  %s\n", "JOB ID", "STATUS", "AGE", "SOURCE")
			termsafe.Println(strings.Repeat("─", 80))
			// #3008: each name on its row. A job of `restore --all` records
			// every path of its version.
			w := termsafe.Stdout()
			for _, j := range jobs {
				age := humanize.RelTime(j.CreatedAt, time.Now(), "ago", "from now")
				termsafe.Printf("%-18s  %-16s  %-10s  %s\n", termsafe.LineFor(w, j.ID), j.Status, age, termsafe.LineFor(w, j.S3URL))
				if j.Selection.DVCStage != "" {
					termsafe.Printf("    stage: %s\n", termsafe.LineFor(w, j.Selection.DVCStage))
				}
				if j.Selection.GitCommit != "" {
					termsafe.Printf("    commit: %s\n", termsafe.LineFor(w, j.Selection.GitCommit))
				}
				if len(j.Selection.FilePaths) > 0 {
					termsafe.Printf("    files: %s\n", linesFor(w, j.Selection.FilePaths))
				}
				if j.EstimatedCostUSD > 0 {
					termsafe.Printf("    est. cost: $%.4f USD\n", j.EstimatedCostUSD)
				}
				if j.Status == restore.JobStatusComplete {
					termsafe.Printf("    restored: %d files, %s\n",
						j.FilesRestored, humanize.Bytes(uint64(j.BytesWritten)))
				}
			}
			if unreadable == nil {
				return nil
			}
			for _, f := range unreadable.Files {
				termsafe.Printf("%-18s  %-16s  %-10s  %s\n", termsafe.LineFor(w, f.ID), "unreadable", "-",
					termsafe.LineFor(w, f.Path))
			}
			return unreadable.On(termsafe.Stderr())
		},
	}
}

// warnStrandedJobs warns on stderr of the restore jobs a release before
// v0.47.0 saved in $XDG_DATA_HOME/restore-jobs, outside the job store, which
// no command reads there (restore.StrandedJobsWarning, #3170). Each `restore
// jobs` command warns of them, and goes on: it acts on none of them.
func warnStrandedJobs() {
	w := termsafe.Stderr()
	if msg := restore.StrandedJobsWarning(func(s string) string { return termsafe.LineFor(w, s) }); msg != "" {
		_, _ = fmt.Fprintf(w, "Warning: %s\n", msg)
	}
}

// newRestoreJobsCheckCmd polls S3 and updates status for pending jobs.
// onStderr is err as stderr shows it: a restore.UnreadableJobsError, which
// names job files, with each name on one line (UnreadableJobsError.On,
// #3008), and any other error as it is.
func onStderr(err error) error {
	var unreadable *restore.UnreadableJobsError
	if errors.As(err, &unreadable) {
		return unreadable.On(termsafe.Stderr())
	}
	return err
}

func newRestoreJobsCheckCmd() *cobra.Command {
	var jobID string
	var existing existingFileFlags // #2128 review, Low 2

	cmd := &cobra.Command{
		Use:   "check [job-id]",
		Args:  cobra.MaximumNArgs(1),
		Short: "Check Glacier restore status for pending jobs",
		Long: `Poll S3 for each pending job and mark jobs as 'ready' when all their chunks
are accessible. If a job ID is given, only that job is checked.

A chunk whose restored copy has expired is requested again, which is billed
again. Before that, the check makes the checks the job's download would make
first, with the job's settings: when that download would be refused as a
whole, nothing is requested.

A refusal a flag lifts leaves the job pending, and names the flag:
--overwrite or --skip-existing for a file already there, --newest-name-wins
for an older version's name for a newer version's file, or --keep-copy for
copies of one file recorded under two spellings of its source root. Give it
to the check of that job, as in 'cargoship restore jobs check <job-id>
--overwrite'. The check records it with the job, as the restore records its
own, makes the checks with it, and requests the retrieval again, and the
job's download then applies it. These flags need the ID of a pending job.

No flag lifts two of the job's files restoring to one path at its destination
(with --flatten, or on a filesystem that ignores case), or a selection that
names no file of its manifest (a content hash, DVC stage or commit it doesn't
hold). Then the check requests nothing, and marks the job failed, as its
download would, so 'restore jobs clean' removes it. For two files at one
path, run the restore again, to separate directories or without --flatten.

Whether the destination ignores case or Unicode normalization, or makes 8.3
short names, is found by writing a probe file there. When that fails, as on a
destination briefly full or read-only, the check assumes the platform's usual
answer. Two files at one path only by such an answer leave the job pending,
and the check names the probe's error: check it again once the destination
can be written, or run the restore again to another destination, as some
probes fail on a destination however often they are made.

Exit status: 0 when every job checked is ready (or none is pending), 75 when
one is still waiting on its Glacier retrieval, and 1 when a job's check failed
or its download would be refused.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				// #2213: the ID given both ways must agree. The positional
				// one won, so `--job-id A B` checked B alone.
				if cmd.Flags().Changed("job-id") && jobID != args[0] {
					return fmt.Errorf("%w: --job-id %q and the job ID %q disagree; give one", ErrUsage, jobID, args[0])
				}
				jobID = args[0]
			}
			given := existing.given()
			if len(given) > 0 && jobID == "" {
				return fmt.Errorf("%w: %s is recorded with one job: give its ID", ErrUsage, strings.Join(given, ", "))
			}

			store, err := restore.NewDefaultStore()
			if err != nil {
				return err
			}
			warnStrandedJobs() // #3170

			var jobs []*restore.Job
			// #3006: a job file it can't read may be a pending job's, so
			// it is a check that failed. It was dropped without a word.
			var unreadable *restore.UnreadableJobsError
			if jobID != "" {
				j, err := store.Load(jobID)
				if err != nil {
					return onStderr(err)
				}
				if len(given) > 0 {
					if err := recordCheckFlags(termsafe.Stdout(), store, j, existing, given); err != nil {
						return err
					}
				}
				jobs = []*restore.Job{j}
			} else {
				jobs, err = store.List()
				if err != nil && !errors.As(err, &unreadable) {
					return err
				}
			}

			pending := make([]*restore.Job, 0)
			for _, j := range jobs {
				if j.Status == restore.JobStatusPendingGlacier {
					pending = append(pending, j)
				}
			}

			if len(pending) == 0 && unreadable == nil {
				termsafe.Println("No pending Glacier restore jobs.")
				return nil
			}

			if len(pending) > 0 {
				termsafe.Printf("Checking %d pending job(s)…\n", len(pending))
			}

			var failed, stillPending int
			for _, j := range pending {
				id := termsafe.LineFor(termsafe.Stdout(), j.ID) // #3008: on its rows, as list shows it
				cfg, err := loadAWSConfig(context.Background(), j.Region, j.Bucket)
				if err != nil {
					termsafe.Printf("  [%s] ⚠️  could not load AWS config: %v\n", id, err)
					failed++
					continue
				}
				s3Client := newS3Client(cfg)
				gr := s3pkg.NewGlacierRestorer(s3Client, j.RestoreDays)

				jobTier, tierErr := s3pkg.ParseRestoreTier(j.Tier) // #998: jobs saved before may hold "bulk"
				if tierErr != nil {
					jobTier = s3pkg.DefaultRestoreTier
				}
				kmsClient := newKMSClient(cfg, s3Client, j.Bucket)
				load := func(ctx context.Context, bucket, prefix, uploadID string, allowRelocated bool) (*manifest.Manifest, error) {
					m, _, err := loadEffectiveManifestTo(ctx, io.Discard, s3Client, kmsClient, bucket, prefix, uploadID, allowRelocated)
					return m, err
				}
				report, err := requestAgain(context.Background(), termsafe.Stdout(), gr, j, jobTier, func() (error, error) {
					return jobRefusal(context.Background(), j, load)
				})
				var refused *downloadRefusedError
				if errors.As(err, &refused) {
					// The job stays pending, for a check once the destination
					// allows it, or one with the flag the refusal names. One
					// whose refusal no flag lifts fails (failUnliftable).
					termsafe.Printf("  [%s] ⚠️  %v%s\n", id, err, failUnliftable(store, j, refused))
					failed++
					continue
				}
				if err != nil {
					termsafe.Printf("  [%s] ⚠️  check failed: %v\n", id, err)
					failed++
					continue
				}

				if report.AllAccessible() {
					now := time.Now()
					j.Status = restore.JobStatusReady
					j.ReadyAt = &now
					if saveErr := store.Save(j); saveErr != nil {
						termsafe.Printf("  [%s] ⚠️  could not save status: %v\n", id, saveErr)
						failed++
					} else {
						termsafe.Printf("  [%s] ✅ ready — run: cargoship restore jobs download %s\n", id, shellArg(j.ID))
					}
				} else {
					inProg := len(report.InProgress) + len(report.Frozen)
					termsafe.Printf("  [%s] ⏳ %d chunk(s) still pending (%s tier)\n", id, inProg, j.Tier)
					stillPending++
				}
			}
			if unreadable == nil {
				return restoreJobsCheckOutcome(len(pending), failed, stillPending)
			}
			// #3008: each name on its row.
			w := termsafe.Stdout()
			for _, f := range unreadable.Files {
				termsafe.Printf("  [%s] ⚠️  can't be read, so it isn't checked: %s\n", termsafe.LineFor(w, f.ID),
					termsafe.LineFor(w, f.Path))
			}
			n := len(unreadable.Files)
			return fmt.Errorf("%w: %w", restoreJobsCheckOutcome(len(pending)+n, failed+n, stillPending),
				unreadable.On(termsafe.Stderr()))
		},
	}

	cmd.Flags().StringVar(&jobID, "job-id", "", "Check only this specific job ID (or give it as the argument; the two must agree)")
	existing.add(cmd)
	cmd.Flags().Lookup("keep-copy").Usage = checkKeepCopyUsage
	return cmd
}

// checkKeepCopyUsage is the help of `restore jobs check --keep-copy` (#2128
// review, nit). The check records the flag as given: it reads no manifest
// to validate it until it makes the download's checks, before it requests a
// retrieval again, and only then.
const checkKeepCopyUsage = "Recorded with the job as given, for its download, which restores the copy recorded as " +
	"this path of a file one version records under two spellings of its Windows source root, and leaves the others " +
	"out. Give the path as recorded or in slash form (c:/data/x.txt). Repeatable, once for each such file. The check " +
	"doesn't validate it: one that names no such copy refuses the checks it makes before it requests a retrieval " +
	"again, and the download refuses it as a usage error"

// given is the names of the flags f holds that were given.
func (f *existingFileFlags) given() []string {
	var names []string
	if f.overwrite {
		names = append(names, "--overwrite")
	}
	if f.skip {
		names = append(names, "--skip-existing")
	}
	if f.newestNameWins {
		names = append(names, "--newest-name-wins")
	}
	if len(f.keepCopies) > 0 {
		names = append(names, "--keep-copy")
	}
	return names
}

// recordInto records f with job, as the restore records its flags (#2128
// review, Low 2): --overwrite or --skip-existing replaces the job's policy,
// --newest-name-wins is added, and --keep-copy replaces the job's copies, as
// the download's do (jobExisting, jobKeepCopies).
func (f *existingFileFlags) recordInto(job *restore.Job) {
	if f.overwrite || f.skip {
		job.Overwrite, job.SkipExisting = f.overwrite, f.skip
	}
	if f.newestNameWins {
		job.NewestNameWins = true
	}
	if len(f.keepCopies) > 0 {
		job.KeepCopies = f.keepCopies
	}
}

// recordCheckFlags records run, the flags `restore jobs check` was given
// (names), with job, saying so on w, so that its check and its download make
// the checks with them (#2128 review, Low 2). A refusal the download's own
// flag lifts couldn't be lifted: the check took none, a pending job's
// download doesn't run, and `restore jobs clean` removes only finished jobs,
// so the job was stuck. Only a pending job's check asks: another job is a
// usage error here, before anything is recorded (notPending).
func recordCheckFlags(w io.Writer, store *restore.Store, job *restore.Job, run existingFileFlags, names []string) error {
	flags := strings.Join(names, ", ")
	if job.Status != restore.JobStatusPendingGlacier {
		return fmt.Errorf("%w: %s", ErrUsage, notPending(job, flags))
	}
	run.recordInto(job)
	if err := store.Save(job); err != nil {
		return fmt.Errorf("record %s with job %s: %w", flags, job.ID, err)
	}
	_, _ = fmt.Fprintf(w, "Recorded %s with job %s, for its check and its download.\n", flags, job.ID)
	return nil
}

// notPending says where flags, given to the check of job, a job that isn't
// pending, go instead (#2128 review, nit): only a ready job's download
// takes them, and a finished job's files are restored again by a restore.
func notPending(job *restore.Job, flags string) string {
	switch job.Status {
	case restore.JobStatusReady:
		return fmt.Sprintf("job %s is ready, not pending: give %s to 'cargoship restore jobs download %s'", job.ID, flags, shellArg(job.ID))
	case restore.JobStatusComplete:
		return fmt.Sprintf("job %s is complete, not pending: it is downloaded; to restore its files again, "+
			"run 'cargoship restore' with %s", job.ID, flags)
	case restore.JobStatusFailed:
		return fmt.Sprintf("job %s failed, and isn't pending: a failed job isn't downloaded again; run 'cargoship "+
			"restore' again, with %s, and 'cargoship restore jobs clean' removes this one", job.ID, flags)
	case restore.JobStatusDownloading:
		return fmt.Sprintf("job %s is downloading, not pending: its download is running, or was interrupted; "+
			"if it was interrupted, run 'cargoship restore' again, with %s", job.ID, flags)
	}
	return fmt.Sprintf("job %s is %s, not pending: only a pending job's check records %s", job.ID, job.Status, flags)
}

// failUnliftable marks j failed when refused, its check's refusal, is one no
// flag lifts (noFlagLifts), as its download would fail it, so that `restore
// jobs clean` removes it, and says so; for any other refusal it does
// nothing, and says nothing. That leaves pending a job whose check was
// canceled, or couldn't create its destination, for a check that can.
//
// A refusal no flag lifts beside one a flag lifts, two files at one path
// and copies of a third, fails too: the download leaves such a job ready
// for its --keep-copy, and then fails it for the collision.
//
// Two files at one path only by an answer assumed because a probe of the
// destination failed, as it does when the destination is briefly full or
// read-only, leave the job pending, and it says so (#2128 review): failed,
// the job would need a new restore, and a retrieval paid for again.
func failUnliftable(store *restore.Store, j *restore.Job, refused *downloadRefusedError) string {
	if unprobed(refused.refusal) {
		return "; that rests on a probe of the destination that failed, so the job stays pending: check it again " +
			"once the destination can be written, or run the restore again to another destination"
	}
	if !noFlagLifts(refused.refusal) {
		return ""
	}
	j.Status, j.Error = restore.JobStatusFailed, refused.refusal.Error()
	if err := store.Save(j); err != nil {
		return fmt.Sprintf(" (and the job couldn't be marked failed: %v)", err)
	}
	return "; no flag lifts that, so the job is marked failed, as its download would be, and 'cargoship restore jobs clean' removes it"
}

// restoreJobsCheckOutcome is the result of `restore jobs check` over checked
// jobs, of which failed couldn't be checked or saved and stillPending wait on
// Glacier (#1461). It exited 0 whatever happened, so a script couldn't tell a
// job that is ready from one whose check failed. A failure is exit 1; with
// none, a job still waiting is ExitPending (75), as restore itself exits
// (#979); every job ready is 0.
func restoreJobsCheckOutcome(checked, failed, stillPending int) error {
	switch {
	case failed > 0:
		return fmt.Errorf("%d of %d restore job check(s) failed", failed, checked)
	case stillPending > 0:
		return fmt.Errorf("%w%w", ErrSilent, ErrPending) // each job's line is printed above
	}
	return nil
}

// jobKeepCopies is the --keep-copy a job's download passes (#1972): this
// run's, when it gives any, else the restore's, saved with the job. Both
// together could name two copies of one file, and a refused job's download
// is where its choice is made again.
func jobKeepCopies(job *restore.Job, run []string) []string {
	if len(run) > 0 {
		return run
	}
	return job.KeepCopies
}

// jobExisting is the existing-file policy a job's download applies (#2128):
// this run's --overwrite or --skip-existing, when it passes one, else the
// one saved with the job, when the download writes to the job's own
// directory (own, jobOwnOutput); saved is whether it is the job's. The
// restore refuses a file already at the destination before it pays for a
// retrieval, so a job is saved only once it was told what to do with one. A
// job saved before v0.52.0 records neither, so its download refuses such a
// file unless it passes a flag, as before. Only an edit of a job's file can
// record both: its download needs a flag of its own.
//
// #2128 review, Low 1: the job was told for its own directory alone, the one
// its restore's pre-flight looked at. A download with --output naming
// another applied the restore's --overwrite there too, and replaced a file no
// --overwrite named. There only the download's own flags count, so it
// refuses such a file unless it passes one.
func jobExisting(job *restore.Job, run existingFileFlags, own bool) (policy manifest.ExistingFilePolicy, saved bool, err error) {
	switch {
	case run.overwrite || run.skip:
		return run.policy(), false, nil
	case !own:
		return manifest.ExistingRefuse, false, nil
	case job.Overwrite && job.SkipExisting:
		return manifest.ExistingRefuse, false, fmt.Errorf("%w: job %s records both --overwrite and --skip-existing; "+
			"pass the one to apply to its download", ErrUsage, job.ID)
	}
	s := existingFileFlags{overwrite: job.Overwrite, skip: job.SkipExisting}
	return s.policy(), job.Overwrite || job.SkipExisting, nil
}

// jobOwnOutput reports whether dest, where a job's download writes, is the
// job's own directory, the one saved with it (#2128 review, Low 1). A path
// that reaches it only through a link, or in another case on a destination
// that ignores case, isn't: the job's policy isn't applied there, and the
// download refuses a file there unless it passes a flag of its own.
func jobOwnOutput(job *restore.Job, dest string) bool {
	return filepath.Clean(job.OutputDir) == filepath.Clean(dest)
}

// savedPolicyLine is what a job's download says when it applies policy, the
// one saved with the job, to the files already in dir (#2128 review, Low 1).
func savedPolicyLine(job *restore.Job, policy manifest.ExistingFilePolicy, dir string) string {
	if policy == manifest.ExistingOverwrite {
		return fmt.Sprintf("⚠️  Files already in %s are replaced: job %s was saved with --overwrite "+
			"(pass --skip-existing to keep them).\n", dir, job.ID)
	}
	return fmt.Sprintf("Files already in %s are kept: job %s was saved with --skip-existing "+
		"(pass --overwrite to replace them).\n", dir, job.ID)
}

// jobTargets is the paths in m that job's download restores: those its
// restore selected. `restore jobs check` asks for them too (#2128 review),
// so both target the same files. The #2714 review: a file the selection
// names twice is named once (DistinctTargets), as BatchRestore restores it
// once, so filesReading counts the files the download restores. It counted
// each name, so a real failure could fit in the count of the repeats, and
// onlyUnchecked took it for an unchecked read, and left the job ready.
func jobTargets(se *manifest.SelectiveExtractor, m *manifest.Manifest, job *restore.Job) ([]string, error) {
	sel := job.Selection
	switch {
	case sel.Hash != "":
		entry, ok := manifest.NewManifestQuery(m).FindFileByHash(sel.Hash)
		if !ok {
			return nil, fmt.Errorf("no file with content hash %q in manifest", sel.Hash)
		}
		return []string{entry.Path}, nil
	case sel.DVCStage != "":
		if paths := se.DVCStagePaths(sel.DVCStage); len(paths) > 0 {
			return se.DistinctTargets(paths), nil
		}
		return nil, fmt.Errorf("no files found for DVC stage %q", sel.DVCStage)
	case sel.GitCommit != "":
		if paths := se.CommitPaths(sel.GitCommit); len(paths) > 0 {
			return se.DistinctTargets(paths), nil
		}
		return nil, fmt.Errorf("no files found for git commit %q", sel.GitCommit)
	case len(sel.FilePaths) > 0:
		return se.DistinctTargets(sel.FilePaths), nil
	}
	return nil, fmt.Errorf("no selection criteria in job %s", job.ID)
}

// uncheckedRead is what the error of a read judgeDownload withholds says, as
// the object's HEAD failed other than as missing. A failed file whose
// reason says it is one a retry may restore (onlyUnchecked).
const uncheckedRead = "not sent, as this download couldn't check the object first"

// withheldRead is the error of a read judgeDownload withholds: its reason,
// uncheckedRead and the HEAD's failure, said, not wrapped, as a read that
// failed with an S3 error sent a GET of each other place the object may be
// (#2465 review, round 3's N1). It wraps the cancellation alone, when the
// HEAD failed with it (canceled): the #2683 review's sixth round, item 4,
// as a HEAD the signal cut fails its file as the signal's, not on its own.
type withheldRead struct {
	error
	canceled bool
}

// Unwrap is context.Canceled when the HEAD failed with it, else nil.
func (e *withheldRead) Unwrap() error {
	if e.canceled {
		return context.Canceled
	}
	return nil
}

// downloadJudgement is what judgeDownload found that the download's outcome
// depends on: unchecked, the objects whose HEAD failed other than as
// missing, whose reads it withheld. A download whose failed files are all
// files of those objects leaves the job ready, to be run again (#2465
// review, round 2's N2). One that failed any other file, a file of a missing
// object among them, doesn't (round 3's N2).
type downloadJudgement struct {
	unchecked []string
}

// judgeDownload judges, through guard, by its HEAD and before any GET, each
// object keys names: those a download of job reads. gr is the restorer
// whose Refuse is guard's (chunkRestorer).
//
// #2148: a read of one guard refuses fails with the refusal and sends no
// request. One the job's restore left out, as its read would be refused
// (RefusedChunkKeys), that this download doesn't refuse, as it is given
// --trust-plaintext-manifest or --trust-manifest-key, or as a lookup that
// failed then passes now, and that is still archived, wasn't retrieved, so
// its files fail: w says so, and how to retrieve it.
//
// #2465 review, N3: it judged only those the restore left out, so one
// moved into GLACIER_IR or an IA class since the restore, by a lifecycle
// rule, was read, and refused only then. Each is judged by its class now.
//
// #2465 review, N1: nor is an object read whose read S3 bills and the
// restore didn't price (ReadClasses), when the restore had a
// --max-restore-cost (MaxRestoreCost): one it left out, or one in a class
// whose reads S3 billed less, or not at all, then (round 2's N3). guard
// withholds its read, which would spend past the cap, and its files fail,
// with the way past, the restore run again, which prices it and applies the
// cap. Without a cap, it is read, and w says what S3 bills for the reads
// (round 2's N1). A job saved before v0.54.0 records no classes, so its
// download reads them as before.
//
// Round 2's N2: when the job records classes, an object it can't HEAD is
// withheld too, naming the HEAD, as nothing is read that wasn't judged, and
// w says which of them the restore left out, as their reads would be
// refused, with the way past. Its error doesn't wrap the HEAD's, so the
// extractor doesn't take a 403 or a NotFound for a miss, and send a GET of
// each other place the object may be (round 3's N1). One whose HEAD found it
// missing, at its key and every other place, is named as missing: a retry
// won't restore its files (round 3's N2). The job of a download that fails
// only files of the others stays ready for it to be run again
// (downloadJudgement).
func judgeDownload(ctx context.Context, w io.Writer, gr *s3pkg.GlacierRestorer, guard *manifest.ManifestStorageGuard,
	bucket string, job *restore.Job, keys []string) downloadJudgement {
	left := make(map[string]bool, len(job.RefusedChunkKeys))
	for _, k := range job.RefusedChunkKeys {
		left[k] = true
	}
	capped := job.MaxRestoreCost > 0
	var archived, unpriced, unchecked, missing []string
	var leftUnchecked int
	var firstErr, firstMissing error
	var cost float64
	for _, k := range keys {
		report, err := gr.Check(ctx, bucket, []string{k}, "")
		switch {
		case err == nil:
		case job.ReadClasses != nil && manifest.IsNotFound(err):
			if firstMissing == nil {
				firstMissing = err
			}
			missing = append(missing, k)
			guard.Withhold(k, fmt.Errorf("not sent, as the object is missing: %v; retrying won't help", err))
			continue
		default:
			if firstErr == nil {
				firstErr = err
			}
			unchecked = append(unchecked, k)
			if job.ReadClasses == nil {
				continue
			}
			refused := ""
			if left[k] {
				leftUnchecked++
				refused = "; its restore left it out, as its read would be refused"
			}
			guard.Withhold(k, &withheldRead{error: fmt.Errorf("%s: %v%s", uncheckedRead, err, refused),
				canceled: errors.Is(err, context.Canceled)})
			continue
		}
		for _, f := range append(slices.Clone(report.Frozen), report.InProgress...) {
			if left[f] {
				archived = append(archived, f)
			}
		}
		if job.ReadClasses == nil {
			continue
		}
		for i := range report.Objects {
			o := &report.Objects[i]
			class, ok := job.ReadClasses[o.Key]
			if !o.ReadBilled() || ok && s3pkg.ReadPricedAt(class, o.StorageClass) {
				continue
			}
			unpriced = append(unpriced, o.Key)
			cost += report.EstimatedCostUSD // this one read's
			if capped {
				guard.Withhold(o.Key, fmt.Errorf("%s is in %s, which S3 bills each GB read of, and the restore that saved this "+
					"job didn't price its read; run `cargoship restore` again as before, with any flag this download was given, "+
					"which prices it and applies --max-restore-cost", o.Key, o.StorageClass))
			}
		}
	}
	switch {
	case len(unchecked) > 0 && job.ReadClasses != nil:
		_, _ = fmt.Fprintf(w, "⚠️  Couldn't check %d of the %d object(s) this download reads, so it doesn't read them: %v\n",
			len(unchecked), len(keys), firstErr)
		listKeys(w, unchecked)
		if leftUnchecked > 0 {
			_, _ = fmt.Fprintf(w, "   %d of them the restore left out, as a read of each would be refused. 💡 If the manifest "+
				"is genuine, pass --trust-plaintext-manifest or --trust-manifest-key to `cargoship restore`, and run it again "+
				"as before\n", leftUnchecked)
		}
	case len(unchecked) > 0:
		_, _ = fmt.Fprintf(w, "⚠️  Couldn't check %d of the %d object(s) this download reads: %v\n", len(unchecked), len(keys), firstErr)
	}
	if len(missing) > 0 {
		_, _ = fmt.Fprintf(w, "⚠️  %d of the %d object(s) this download reads are missing, at their keys and every other place "+
			"they may be, so their files fail, and retrying won't help: %v\n", len(missing), len(keys), firstMissing)
		listKeys(w, missing)
	}
	if len(archived) > 0 {
		_, _ = fmt.Fprintf(w, "⚠️  The restore didn't retrieve %d object(s), as their reads would be refused, and they are still archived, "+
			"so their files fail. This download doesn't refuse them; to restore their files, run the restore again, "+
			"with the same flag if you gave one, which requests their retrieval:\n", len(archived))
		listKeys(w, archived)
	}
	switch {
	case len(unpriced) > 0 && capped:
		_, _ = fmt.Fprintf(w, "⚠️  The restore didn't price the reads of %d object(s) S3 bills each GB read of. This download "+
			"doesn't read them, as the restore had a --max-restore-cost of $%.4f: to restore their files, run `cargoship "+
			"restore` again as before, with any flag this download was given, which prices them and applies the cap (#2458):\n",
			len(unpriced), job.MaxRestoreCost)
		listKeys(w, unpriced)
	case len(unpriced) > 0:
		_, _ = fmt.Fprintf(w, "⚠️  The restore didn't price the reads of %d object(s) S3 bills each GB read of, and had no "+
			"--max-restore-cost: this download reads them, which S3 bills about $%.4f (#2458):\n", len(unpriced), cost)
		listKeys(w, unpriced)
	}
	if job.ReadClasses == nil {
		return downloadJudgement{}
	}
	return downloadJudgement{unchecked: unchecked}
}

// downloadReads is what a `restore jobs download` of targets, through se, to
// dir reads, as the process that writes them (#3185 round 2): it probes dir
// first (ProbeDestination), so the files --skip-existing keeps there
// (skipped) are those BatchRestore, deciding by the same answers, keeps. It
// asks again, as the restore's probes were another process's.
//
// Round 3: keys are the restore's one key set, those its pre-flight
// retrieved, priced and saved with the job, of RetrievedTargets, which no
// probe's answer decides, but for the chunks only the files skipped keeps,
// or merged refuses, need (keysPast). The download HEADs, judges and counts
// those and no other, and reads some of them. They were the chunks of every
// target but those, so a superseded name's the restore didn't retrieve was
// HEADed, and listed as a read the restore didn't price. written are the
// targets it expects to write (WrittenTargets), which no superseded name is
// among: those it counts the files of that read an unchecked object of
// (uncheckedFiles).
func downloadReads(se restoreTargets, targets []string, dir string, merged []manifest.RefusedTarget) (skipped, keys,
	written []string) {
	se.ProbeDestination(targets, dir)
	skipped = se.SkippedTargets(targets, dir)
	keys = keysPast(se, se.RetrievedTargets(targets, dir), merged, skipped)
	return skipped, keys, se.WrittenTargets(targets, dir)
}

// uncheckedFiles is how many of written, the files a download expects to
// write (downloadReads), read one of unchecked, the objects it couldn't
// check first (filesReading), but for merged, each file a prune before
// v0.52.0 merged into the version, whose reads it refuses (#2689 review
// round 12, 2): a merged file that fails is counted by the write
// (RestoreStats.MergedRefused, #3185 round 8), so none is counted twice.
// It is of the set the download expects to write, before it writes, so it
// can count a file the write doesn't (#3220).
func uncheckedFiles(se restoreTargets, written []string, merged []manifest.RefusedTarget, unchecked []string) int64 {
	names := make([]string, 0, len(merged))
	for _, r := range merged {
		names = append(names, r.Target)
	}
	return filesReading(se, written, names, unchecked)
}

// filesReading is how many of targets, but those in skipped, a download
// reads from one of keys: their files fail when its reads of keys do. Each
// file is in one object.
func filesReading(se restoreTargets, targets, skipped, keys []string) int64 {
	if len(keys) == 0 {
		return 0
	}
	want := make(map[string]bool, len(keys))
	for _, k := range keys {
		want[k] = true
	}
	gone := make(map[string]bool, len(skipped))
	for _, t := range skipped {
		gone[t] = true
	}
	var n int64
	for _, t := range targets {
		if gone[t] {
			continue
		}
		if slices.ContainsFunc(se.ChunkKeysForPaths([]string{t}), func(k string) bool { return want[k] }) {
			n++
		}
	}
	return n
}

// onlyUnchecked reports whether each file stats failed is one of the n
// files a download read from objects it couldn't check first, and withheld
// the reads of (uncheckedRead): each reason stats records says so, and no
// more files failed than n, past the reasons it keeps (#2465 review, round
// 3's N2). n counts, and a reason may be, a file --skip-existing kept that
// was gone by the time it would be read too (manifest.ErrKeptGone, #2475).
//
// n is of the files the download writes that read an unchecked object
// (uncheckedFiles), and those the write failed as gone or as merged
// (downloadStaysReady), so Failed is compared with it alone (#3185 round 4). A file a newer name supersedes, or
// a copy left out (#1972), is neither in n nor failed. Before, n counted
// them, so they were added to Failed past the reasons kept (#2465 review,
// round 4's N1); once n no longer counted them, a download whose only
// failures were its unchecked reads was saved failed, and its retrieval had
// to be paid for again. n can count more than the download writes only where
// its probe of the destination failed and the write's, asked again, answered
// and left a name out: a failure past the reasons kept then leaves the job
// ready for one more download, which counts by that answer.
func onlyUnchecked(stats *manifest.RestoreStats, n int64) bool {
	return onlyUncheckedOr(stats, n, nil)
}

// onlyUncheckedOr is onlyUnchecked, where a reason refused holds, a merged
// file's that the download refused (CompactedRootRefused), says so too
// (#2689 review round 12, 2).
func onlyUncheckedOr(stats *manifest.RestoreStats, n int64, refused map[string]bool) bool {
	if stats.Failed > n {
		return false
	}
	for _, r := range stats.Errors {
		if !strings.Contains(r, uncheckedRead) && !strings.Contains(r, manifest.ErrKeptGone.Error()) && !refused[r] {
			return false
		}
	}
	return true
}

// downloadRefusals names on w each of merged, the files a prune before
// v0.52.0 merged into the version whose reads the download refuses
// (printMerged), and is uncheckedFiles of written. #3185 round 7: a message
// before the write may name more files than fail, worded so that it is true
// of each, and an exact count comes only from the write's own result
// (RestoreStats.MergedRefused). Round 6 named only those of written, as
// files that will fail, and missed a file the write still refuses: one
// --skip-existing kept that was gone by the time it would be read, one the
// write asks the destination about again and writes, or one the
// destination's name rules refuse (UnwritableTargets).
func downloadRefusals(w io.Writer, se restoreTargets, written []string, merged []manifest.RefusedTarget,
	unchecked []string) int64 {
	printMerged(w, merged)
	return uncheckedFiles(se, written, merged, unchecked)
}

// printMerged says on w which of the download's targets are files a prune
// before v0.52.0 merged into the version, whose reads it refuses, as their
// manifest's read couldn't tell they are the dataset's (merged), with why,
// which names the listing that failed: the first maxListedCopies of them,
// and how many more. It claims of each only what holds of each: the
// download fails it if it writes it, and fetches nothing for it. One it
// doesn't write, as a newer name supersedes it or --skip-existing keeps
// it, doesn't fail.
func printMerged(w io.Writer, merged []manifest.RefusedTarget) {
	if len(merged) == 0 {
		return
	}
	_, _ = fmt.Fprintf(w, "⚠️  %d file(s) a prune before v0.52.0 merged into the version can't be read, as the read of "+
		"the manifest couldn't tell each is the dataset's: each one this download writes fails, and nothing is requested "+
		"or fetched for any of them:\n", len(merged))
	for i, r := range merged {
		if i == maxListedCopies {
			_, _ = fmt.Fprintf(w, "     and %d more\n", len(merged)-i)
			break
		}
		_, _ = fmt.Fprintf(w, "     %s\n", r.Err)
	}
}

// downloadStaysReady reports whether a download whose files failed leaves
// its job ready, to be downloaded again, rather than failed: each failed as
// a read of an object it couldn't check first (judged.unchecked), as a file
// --skip-existing kept that was gone by then (#2475), or as a merged file it
// refused (#2689 review round 12, 2), with one of the refusals of merged,
// every one of the download's targets CompactedRootRefused returns.
//
// n, which onlyUnchecked compares Failed with (#3185 round 8), is
// unchecked, the files the download expected to write that read an
// unchecked object but for the merged ones (uncheckedFiles), and what the
// write failed as gone (stats.KeptGone) or as merged (stats.MergedRefused).
// No file is in two of them: the write refuses a merged file before it
// would call one gone. As round 7 has the ready text, the merged and gone
// files come from the write's own result. Round 7 took merged from the set
// the download expected to write, so a merged file the write refused after
// all, one --skip-existing kept that was gone by then, had a refusal the
// decision didn't accept, and the job was saved failed: its retrieval was to
// be paid for again. unchecked, from that set, can still count a file the
// write doesn't (#3220).
func downloadStaysReady(stats *manifest.RestoreStats, judged downloadJudgement, unchecked int64,
	merged []manifest.RefusedTarget) bool {
	return (len(judged.unchecked) > 0 || stats.KeptGone > 0 || stats.MergedRefused > 0) &&
		onlyUncheckedOr(stats, unchecked+stats.KeptGone+stats.MergedRefused, refusalTexts(merged))
}

// refusalTexts is the text of each refusal of refused, as RestoreStats
// records the reason a file failed.
func refusalTexts(refused []manifest.RefusedTarget) map[string]bool {
	texts := make(map[string]bool, len(refused))
	for _, r := range refused {
		texts[r.Err.Error()] = true
	}
	return texts
}

// readyWhy is why a download's job stays ready, as the files it failed are
// only those of the unchecked objects it couldn't check first, and the gone
// files: those --skip-existing kept, gone by the time they would be read
// (#2475).
func readyWhy(unchecked int, gone int64) string {
	switch {
	case gone == 0:
		return fmt.Sprintf("%d object(s) couldn't be checked, and only their files failed", unchecked)
	case unchecked == 0:
		return fmt.Sprintf("%d file(s) --skip-existing kept were gone by the time they would be read, and only they failed",
			gone)
	}
	return fmt.Sprintf("%d object(s) couldn't be checked, and %d file(s) --skip-existing kept were gone by the time they "+
		"would be read, and only those files failed", unchecked, gone)
}

// mergedReadyWhy is readyWhy of a download that also failed merged files it
// refused (CompactedRootRefused, #2689 review round 12, 2), merged of them:
// the write's own count (RestoreStats.MergedRefused, #3185 round 7), not
// the count of a list made before it.
func mergedReadyWhy(unchecked int, gone, merged int64) string {
	if merged == 0 {
		return readyWhy(unchecked, gone)
	}
	refused := fmt.Sprintf("%d file(s) a prune before v0.52.0 merged into the version were refused, each for the "+
		"reason given", merged)
	if unchecked == 0 && gone == 0 {
		return refused + ", and only they failed"
	}
	return fmt.Sprintf("%s, %d object(s) couldn't be checked, and %d file(s) --skip-existing kept were gone by the "+
		"time they would be read, and only those files failed", refused, unchecked, gone)
}

// downloadRetry is how to retry the download of job, which stats restored
// some of: with --skip-existing when files it restores are already there,
// written by it or kept by its --skip-existing, and the job doesn't record
// the flag, as a download refuses a file already there by default (#2465
// review, round 3's N3). The job's ID is quoted for the user's shell
// (shellArg, #2046).
func downloadRetry(job *restore.Job, stats *manifest.RestoreStats) string {
	if there := stats.Restored + stats.Skipped; there > 0 && !job.SkipExisting {
		return fmt.Sprintf("run `cargoship restore jobs download %s --skip-existing` to retry, which keeps the %d file(s) "+
			"already there", shellArg(job.ID), there)
	}
	return fmt.Sprintf("run `cargoship restore jobs download %s` again to retry", shellArg(job.ID))
}

// listKeys lists keys on w, one to a line: the first maxListedCopies of
// them, and how many more.
func listKeys(w io.Writer, keys []string) {
	for i, k := range keys {
		if i == maxListedCopies {
			_, _ = fmt.Fprintf(w, "     and %d more\n", len(keys)-i)
			return
		}
		_, _ = fmt.Fprintf(w, "     %s\n", k)
	}
}

// jobTrustHint is the way past err, the refusal of a download of job
// (manifestTrustHint). When the job's restore left out objects whose reads
// it refused (RefusedChunkKeys, #2148), it neither retrieved nor priced
// them, so a download given the flag fails the files of the archived ones
// (#2454 review, N2), and of the others when the restore had a
// --max-restore-cost (#2465 review, N1), and marks the job failed. The
// restore, run again with the flag, prices them and applies
// --max-restore-cost, and restores them, or, when some are archived,
// requests their retrieval and saves a new job that downloads them (#2465
// review, N2). Each flag the hint names is to be passed to the restore
// (#2454 review, R2). An error that names no flag, a check that couldn't run
// alone, is run again (retryCheckHint), with nothing for the restore; with
// refusals, that comes last (#2404 review round 5, nit 5).
func jobTrustHint(err error, job *restore.Job) string {
	if len(job.RefusedChunkKeys) == 0 || uncheckedOnly(err) {
		return manifestTrustHint(err)
	}
	return fmt.Sprintf("%s, and run it again as before: this job's restore left out %d object(s), as their reads would "+
		"be refused, and neither retrieved nor priced them; the restore given the flag prices them and applies "+
		"--max-restore-cost, and restores them, or, when some are archived, requests their retrieval and saves a new job "+
		"that downloads them%s", flagHintTo(err, " to `cargoship restore`"), len(job.RefusedChunkKeys), retrySuffix(err))
}

// jobRefusal is how `restore jobs check` asks, before it requests a job's
// retrieval again, whether the job's download would be refused as a whole
// (#2128 review): refusal is that download's error, with the settings saved
// with the job, against its destination as it is now. As the restore's
// pre-flight does, it makes the destination if it isn't there, writes and
// removes probe files, and removes what it made.
//
// unchecked is why it couldn't ask: the job's manifest can't be read now,
// or its file records both policies, which its download's flag settles.
// Then the retrieval is requested again as before, and the download reads
// the manifest again, and says why it can't, or makes the checks.
//
// #2128 review: a selection that names no file of the manifest it read
// (jobTargets) is a refusal, a *jobSelectionError: the download fails the
// same way whatever its flags, so a retrieval requested again is paid for a
// download that can't run.
//
// load reads the manifest, as the download reads it (loadEffectiveManifest).
func jobRefusal(ctx context.Context, job *restore.Job, load manifestLoader) (refusal, unchecked error) {
	dest, err := jobOutputDir(job, "")
	if err != nil {
		return nil, err
	}
	policy, _, err := jobExisting(job, existingFileFlags{}, true)
	if err != nil {
		return nil, err
	}
	bucket, prefix, uploadID, err := jobUploadLocation(job)
	if err != nil {
		return nil, err
	}
	m, err := load(ctx, bucket, prefix, uploadID, job.AllowRelocated)
	if err != nil {
		return nil, fmt.Errorf("load manifest: %w", err)
	}
	// It reads no object: the storage is never asked.
	se := oneCallExtractor(m, nil).SetBucket(bucket).SetPrefix(prefix).
		SetFlatten(job.Flatten).
		SetExisting(policy).
		SetNewestNameWins(job.NewestNameWins).
		SetKeepCopies(job.KeepCopies)
	targets, err := jobTargets(se, m, job)
	if err != nil {
		return &jobSelectionError{err: err}, nil
	}
	return se.RestoreRefusal(ctx, targets, dest), nil
}

// jobSelectionError is a job whose selection names no file of its manifest
// (jobTargets): its download fails the same way whatever flags it is given
// (#2128 review).
type jobSelectionError struct{ err error }

func (e *jobSelectionError) Error() string { return e.err.Error() }

func (e *jobSelectionError) Unwrap() error { return e.err }

// manifestLoader reads the effective manifest of upload uploadID under
// bucket and prefix.
type manifestLoader func(ctx context.Context, bucket, prefix, uploadID string, allowRelocated bool) (*manifest.Manifest, error)

// downloadRefusedError is requestAgain's refusal (#2128 review): frozen
// chunks of job were archived again, and not requested again, since its
// download would be refused with refusal.
type downloadRefusedError struct {
	job     string
	frozen  int
	refusal error
}

// Error says what was refused, and, for a refusal a flag lifts
// (flagLiftsRefusal), that the check of the job takes that flag (#2128
// review, Low 2).
func (e *downloadRefusedError) Error() string {
	s := fmt.Sprintf("%d chunk(s) archived again, not requested again: its download would be refused "+
		"(no retrieval was requested): %v", e.frozen, e.refusal)
	if flagLiftsRefusal(e.refusal) {
		s += fmt.Sprintf("; to lift it, pass the flag it names to `cargoship restore jobs check %s`, which records it "+
			"with the job, for its download too, and requests the retrieval again", shellArg(e.job))
	}
	return s
}

// flagLiftsRefusal reports whether refusal, a download's, is one a flag
// lifts: --overwrite or --skip-existing (#915), --newest-name-wins (#1043),
// or --keep-copy (#1972), and holds none no flag lifts (noFlagLifts).
func flagLiftsRefusal(refusal error) bool {
	if noFlagLifts(refusal) {
		return false
	}
	for _, err := range []error{manifest.ErrExistingFiles, manifest.ErrSupersededNames, manifest.ErrTwoCopies, manifest.ErrKeepCopy} {
		if errors.Is(refusal, err) {
			return true
		}
	}
	return false
}

// noFlagLifts reports whether refusal, a download's, holds one no flag
// lifts (#2128 review): a selection that names no file of the job's
// manifest (jobSelectionError), or two of its files that restore to one
// path at its destination (#908), which a restore to separate directories,
// or without --flatten, avoids. Two files at one path only by an answer
// assumed because a probe of the destination failed (unprobed) aren't: a
// check once the destination can be written may find them two paths.
func noFlagLifts(refusal error) bool {
	var sel *jobSelectionError
	return errors.As(refusal, &sel) || errors.Is(refusal, manifest.ErrOutputCollision) && !unprobed(refusal)
}

// unprobed reports whether refusal is two files at one path only by an
// answer assumed because a probe of the destination failed
// (manifest.ErrProbeFailed, #2128 review), or, under --newest-name-wins, an
// older name a newer one supersedes only by such an answer (#3185 round 2).
func unprobed(refusal error) bool {
	return errors.Is(refusal, manifest.ErrOutputCollision) && errors.Is(refusal, manifest.ErrProbeFailed)
}

func (e *downloadRefusedError) Unwrap() error { return e.refusal }

// requestAgain is `restore jobs check`'s look at job j's chunks. The job's
// retrieval was approved when it was saved, so the retrieval of a chunk
// found archived again, its restored copy expired, is requested again,
// which is billed again. #2128 review: it asks first whether the job's
// download would be refused as a whole (ask, jobRefusal), as the restore
// that saved the job was asked. When it would, nothing is requested, and
// the error is a *downloadRefusedError. When ask couldn't tell, it says so
// on w and requests again, as before.
func requestAgain(ctx context.Context, w io.Writer, gr *s3pkg.GlacierRestorer, j *restore.Job, tier s3pkg.RestoreTier,
	ask func() (refusal, unchecked error)) (*s3pkg.AccessibilityReport, error) {
	report, err := gr.Check(ctx, j.Bucket, j.ChunkKeys, tier)
	if err != nil {
		return nil, err
	}
	if len(report.Frozen) > 0 {
		refusal, unchecked := ask()
		if refusal != nil {
			return nil, &downloadRefusedError{job: j.ID, frozen: len(report.Frozen), refusal: refusal}
		}
		if unchecked != nil {
			_, _ = fmt.Fprintf(w, "  [%s] ⚠️  couldn't check its download before requesting its retrieval again: %v\n",
				termsafe.LineFor(w, j.ID), unchecked)
		}
	}
	if err := gr.RequestRestore(ctx, j.Bucket, report, tier); err != nil {
		return nil, err
	}
	return report, nil
}

// newRestoreJobsDownloadCmd downloads files from a ready restore job.
func newRestoreJobsDownloadCmd() *cobra.Command {
	var outputOverride string
	var existing existingFileFlags // #915
	var trustPlaintext bool        // #1560
	var trustKeys manifestKeys     // #2300
	var allowRelocated bool        // #1619
	var allowMixed bool            // #1713 review

	cmd := &cobra.Command{
		Use:   "download <job-id>",
		Short: "Download files from a ready restore job",
		Long: `Download the files for a restore job whose Glacier restore has completed.
The job must be in 'ready' status (run 'restore jobs check' first if unsure).

A job saved by 'restore --overwrite' or 'restore --skip-existing' does the same
with files already at the destination, unless the download passes either flag,
which replaces it, and says so when it does. That applies to the job's own
directory only. A download with --output naming another directory applies only
its own flags, so it refuses files already there unless it passes one; the job
then names that directory, and no longer records the restore's flag. A job
saved before v0.52.0 doesn't record them: its download refuses such files
unless it passes one, and the job stays ready.

A job saved by 'restore --allow-relocated' downloads the copied or moved
upload as that restore read it. A job saved before v0.52.0 doesn't record the
flag: its download is refused, and the job stays ready for a run with
--allow-relocated.

Likewise a job saved by 'restore --allow-mixed-roots' downloads a version whose
files don't share one source root. A job saved without it, as every job
before v0.52.0 was, is refused for such a version, and stays ready for a run
with --allow-mixed-roots.

Two files that restore to one path at the destination (with --flatten, or on
a filesystem that ignores case) fail the job, as nothing written could hold
both. Whether the destination ignores case or Unicode normalization, or makes
8.3 short names, is found by writing a probe file there. When that fails, as
on a destination briefly full or read-only, the download assumes the
platform's usual answer. Two files at one path only by such an answer leave
the job ready instead: the error names the probe's, and says to download it
again once the destination can be written, or to another destination with
--output, as some probes fail on a destination however often they are made.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			jobID := args[0]
			// #2661: SIGINT and SIGTERM stop the download, as they stop
			// restore's (#2619): it removes the temporary files of the files
			// it was writing, and exits 130 or 143. The job is set back to
			// ready, not left "downloading", which its next download refused.
			ctx, signals := catchReadSignals("download of job "+jobID, "restored")
			var store *restore.Store
			var job *restore.Job
			downloading := false // job is marked downloading
			defer func() {
				err = signals.outcome(cmd.ErrOrStderr(), err)
				var stopped *readInterruptedError
				if !downloading || !errors.As(err, &stopped) {
					return
				}
				job.Status, job.Error, job.CompletedAt = restore.JobStatusReady, "", nil
				job.FilesRestored, job.BytesWritten = 0, 0
				if serr := store.Save(job); serr != nil {
					err = fmt.Errorf("%w (and the job couldn't be set back to ready: %v)", err, serr)
				}
			}()
			if store, err = restore.NewDefaultStore(); err != nil {
				return err
			}
			warnStrandedJobs() // #3170
			if job, err = store.Load(jobID); err != nil {
				return onStderr(err)
			}

			switch job.Status {
			case restore.JobStatusPendingGlacier:
				// #979: the same "not yet" exit code as the restore that saved it.
				return fmt.Errorf("%w: job %s is still pending Glacier restoration — run 'restore jobs check' first", ErrPending, jobID)
			case restore.JobStatusComplete:
				termsafe.Printf("Job %s already completed (%d files, %s).\n",
					jobID, job.FilesRestored, humanize.Bytes(uint64(job.BytesWritten)))
				return nil
			case restore.JobStatusFailed:
				return fmt.Errorf("job %s previously failed: %s", jobID, job.Error)
			case restore.JobStatusDownloading:
				return fmt.Errorf("job %s appears to be downloading already (or was interrupted — delete and re-run if stuck)", jobID)
			}
			// #2128: this run's policy, or the job's, before the job is touched.
			dest, err := jobOutputDir(job, outputOverride)
			if err != nil {
				return err
			}
			own := jobOwnOutput(job, dest)
			policy, saved, err := jobExisting(job, existing, own)
			if err != nil {
				return err
			}
			if !own {
				// #2128 review, Low 1: the job is saved with this --output, so
				// the next download writes there with none, and the job's
				// policy, given for its own directory alone, goes with it.
				job.Overwrite, job.SkipExisting = false, false
			}
			job.OutputDir = dest
			// #2661: the same command again applies the same policy: the
			// job's, as it is saved, or the flags it passes again.
			applied := existingFileFlags{overwrite: policy == manifest.ExistingOverwrite, skip: policy == manifest.ExistingSkip}
			signals.finishBy(dest, "the job stays ready: "+againUnder(&applied, "run the same command again", "", "download the rest"),
				"the job stays ready: run the same command again")

			// Mark downloading.
			job.Status = restore.JobStatusDownloading
			if err := store.Save(job); err != nil {
				return err
			}
			downloading = true

			cfg, err := loadAWSConfig(ctx, job.Region, job.Bucket)
			if err != nil {
				return fmt.Errorf("load AWS config: %w", err)
			}
			s3Client := newS3Client(cfg)
			kmsClient := newKMSClient(cfg, s3Client, job.Bucket)

			bucket, actualPrefix, uploadID, err := jobUploadLocation(job)
			if err != nil {
				return err
			}

			// #917: resolve the chain like `restore` does (#552); a plain download
			// of an incremental version restored only its own changed files.
			// #1619: the restore's --allow-relocated, saved with the job, or
			// this run's, for a job saved before it was.
			m, es, err := loadEffectiveManifest(ctx, s3Client, kmsClient, bucket, actualPrefix, uploadID,
				job.AllowRelocated || allowRelocated)
			if err != nil {
				return manifestLoadFailed(store, job, err)
			}
			// #1713 review: as restore refuses it, with the restore's
			// --allow-mixed-roots, saved with the job, or this run's. Nothing
			// is written, so the job stays ready for a run with the flag.
			if es.mixedRoots.any() && !job.AllowMixedRoots && !allowMixed {
				refusal := es.mixedRoots.refusal("download", uploadID, fmt.Sprintf("re-run `cargoship restore jobs "+
					"download %s --allow-mixed-roots` to download it anyway", shellArg(jobID)))
				job.Status = restore.JobStatusReady
				if sErr := store.Save(job); sErr != nil {
					return fmt.Errorf("%w (and the job couldn't be set back to ready: %v)", refusal, sErr)
				}
				return refusal
			}

			// SetBucket/SetPrefix: fetch from where the job's manifest was read,
			// not the location recorded in the manifest (#335, #1032). #1560:
			// as restore, refuse data whose plaintext manifest isn't stored
			// under the data's KMS key, or whose chain has one (#1615), unless
			// the restore's --trust-plaintext-manifest, saved with the job
			// (#2214), or this run's says to read it.
			storage := es.readGuard(s3Client, kmsClient, bucket, actualPrefix, uploadID, job.TrustPlaintext || trustPlaintext,
				append(append([]string(nil), job.TrustManifestKeys...), trustKeys...))
			se := oneCallExtractor(m, storage).SetBucket(bucket).SetPrefix(actualPrefix).
				SetVerify(!job.NoVerify).
				SetFlatten(job.Flatten).
				SetExisting(policy).
				SetNewestNameWins(job.NewestNameWins || existing.newestNameWins). // #1433: the restore's, or this run's
				SetKeepCopies(jobKeepCopies(job, existing.keepCopies))            // #1972

			if saved {
				termsafe.Print(savedPolicyLine(job, policy, job.OutputDir))
			}
			termsafe.Printf("🚀 Restoring files to %s…\n", job.OutputDir)

			var stats *manifest.RestoreStats
			var judged downloadJudgement
			var readsUnchecked int64
			targets, err := jobTargets(se, m, job) // the files `restore jobs check` asks about (#2128 review)
			// #2689 review round 2: as restore refuses it, before it reads
			// anything, a file of a compacted version's root whose read
			// couldn't tell it is the dataset's. Review round 12, 2: that
			// file alone. The whole download was refused, and the job set
			// back to ready: its targets are fixed, so each run was refused
			// again, and the retrieval paid for its other files could
			// expire unused. BatchRestore fails it, unread, with why
			// (CompactedRootRefused), and the job stays ready for it.
			var merged []manifest.RefusedTarget
			if err == nil {
				merged = se.CompactedRootRefused(targets)
				// #2148, #2465 review N1 and N3: each object the download
				// reads, but for those only the files --skip-existing keeps
				// need, is judged by its HEAD first, so a read the guard
				// refuses, or that S3 bills and the restore didn't price,
				// sends no request. #2475: BatchRestore keeps those files,
				// and reads none of them: one gone while the HEADs ran
				// fails, unread, as its object may not have been judged.
				skipped, keys, written := downloadReads(se, targets, job.OutputDir, merged)
				judged = judgeDownload(ctx, termsafe.Stdout(), chunkRestorer(s3Client, job.RestoreDays, se, storage), storage, bucket,
					job, keys)
				readsUnchecked = downloadRefusals(termsafe.Stdout(), se, written, merged, judged.unchecked)
				stats, err = se.SetKeptTargets(skipped).BatchRestore(ctx, targets, job.OutputDir)
				signals.read(stats)
			}

			// #2683 review, seventh round: BatchRestore returns its stats or
			// its error, never both, so an error here comes with no files
			// the signal stopped (stats.Canceled), and the signal's warning
			// says nothing of the job staying ready that downloadFailed
			// would save failed.
			if err != nil {
				return downloadFailed(store, job, err)
			}
			for _, n := range storage.Notes() {
				termsafe.Printf("⚠️  %s\n", n)
			}
			printSlashed(cmd.ErrOrStderr(), "Restored", stats.Slashed)
			printCopies(cmd.ErrOrStderr(), stats)
			if serr := storage.Err(); serr != nil {
				// Nothing was written from the refused manifest: the job stays
				// ready, for a run with --trust-plaintext-manifest or
				// --trust-manifest-key.
				job.Status = restore.JobStatusReady
				return savedAs(store, job, fmt.Errorf("restore refused: %w; %s", serr, jobTrustHint(serr, job)))
			}

			now := time.Now()
			job.Status = restore.JobStatusComplete
			job.CompletedAt = &now
			job.FilesRestored = stats.Restored
			job.BytesWritten = stats.Bytes
			// #905: a job that restored some files and failed others is not complete.
			outcome := restoreOutcomeError(stats)
			if outcome != nil {
				job.Status = restore.JobStatusFailed
				job.Error = outcome.Error()
			}
			// #2683 review, sixth round, item 3: files the signal stopped,
			// beside others that failed on their own, are downloaded by the
			// run again, under --skip-existing, which reads the others
			// again too: the job stays ready, as the signal's warning says
			// (readSignals.outcome). It was saved failed, so that run was
			// refused, and the job had to be deleted and its retrieval paid
			// for again.
			if outcome != nil && stats.Canceled > 0 {
				job.Status, job.Error, job.CompletedAt = restore.JobStatusReady, "", nil
			}
			// #2465 review, round 2's N2: a file not read as its object
			// couldn't be checked first, after the SDK's retries, fails for
			// now: the job stays ready, for the download to be run again,
			// rather than failed for good, which would take the restore run
			// again. Round 3's N2: only when each file that failed is one,
			// as a retry restores no other. #2475: as does a file
			// --skip-existing kept, gone while the HEADs ran, which a retry
			// judges, and reads.
			// #2689 review round 12, 2: and a merged file refused, as a
			// retry once its refusal is resolved reads it.
			if outcome != nil && downloadStaysReady(stats, judged, readsUnchecked, merged) {
				job.Status, job.Error, job.CompletedAt = restore.JobStatusReady, "", nil
				outcome = fmt.Errorf("%w; %s, so the job stays ready: %s", outcome, mergedReadyWhy(len(judged.unchecked),
					stats.KeptGone, stats.MergedRefused), downloadRetry(job, stats))
			}
			if err := store.Save(job); err != nil {
				termsafe.Printf("⚠️  could not save final job status: %v\n", err)
			}

			// #905: the banner and exit code must agree with the counts.
			switch {
			case stats.Failed == 0:
				termsafe.Printf("✅ Restore complete!\n")
			case stats.Restored == 0:
				termsafe.Printf("❌ Restore failed: no files were restored\n")
			default:
				termsafe.Printf("⚠️  Restore incomplete\n")
			}
			termsafe.Printf("   Files restored:    %d\n", stats.Restored)
			if stats.Failed > 0 {
				termsafe.Printf("   Files failed:      %d\n", stats.Failed)
			}
			termsafe.Printf("   Data written:      %s\n", humanize.Bytes(uint64(stats.Bytes)))
			termsafe.Print(downloadedLine(m, stats.ChunksDownloaded)) // #1310
			termsafe.Printf("   Output directory:  %s\n", job.OutputDir)
			return outcome
		},
	}

	cmd.Flags().StringVar(&outputOverride, "output", "", "Restore into this directory instead of the one saved with the job")
	existing.add(cmd)
	addTrustPlaintextManifestFlag(cmd, &trustPlaintext)  // #1560
	addTrustManifestKeyFlag(cmd, &trustKeys)             // #2300
	addAllowRelocatedFlag(cmd, &allowRelocated)          // #1619
	addAllowMixedRootsFlag(cmd, &allowMixed, "Download") // #1713 review: for a job saved without it
	return cmd
}

// newRestoreJobsCleanCmd removes old completed/failed jobs.
func newRestoreJobsCleanCmd() *cobra.Command {
	var olderThan string

	cmd := &cobra.Command{
		Use:   "clean",
		Args:  cobra.NoArgs,
		Short: "Remove completed and failed restore jobs",
		Long:  `Delete completed and failed restore jobs older than the given duration (default: 24h).`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			age := 24 * time.Hour
			if olderThan != "" {
				var err error
				age, err = parseAge(olderThan)
				if err != nil {
					return fmt.Errorf("%w: --older-than: %w", ErrUsage, err)
				}
			}

			store, err := restore.NewDefaultStore()
			if err != nil {
				return err
			}
			warnStrandedJobs() // #3170
			// #3006: a job file it can't read is left, and fails the clean.
			// #3170 review, round 3: so does a finished job it didn't remove.
			removed, err := store.CleanCompleted(age)
			var unreadable *restore.UnreadableJobsError
			var notRemoved *restore.NotRemovedJobsError
			isUnreadable, isNotRemoved := errors.As(err, &unreadable), errors.As(err, &notRemoved)
			if err != nil && !isUnreadable && !isNotRemoved {
				return err
			}
			if removed == 0 {
				termsafe.Println("No jobs to clean.")
			} else {
				termsafe.Printf("Removed %d job(s).\n", removed)
			}
			var left []error
			if notRemoved != nil {
				termsafe.Printf("Left %d finished job(s) that couldn't be removed.\n", len(notRemoved.Errs))
				left = append(left, notRemoved)
			}
			if unreadable != nil {
				termsafe.Printf("Left %d job file(s) that can't be read, as each may be a pending job's.\n", len(unreadable.Files))
				left = append(left, unreadable.On(termsafe.Stderr()))
			}
			return errors.Join(left...)
		},
	}

	cmd.Flags().StringVar(&olderThan, "older-than", "24h", "Remove jobs older than this duration (e.g. 72h, 7d)")
	return cmd
}

// jobUploadLocation returns where a job's upload lives: the location the
// restore resolved (#917), which every job records (restore.Store's read
// refuses one that doesn't, #3170). A job saved before #917 recorded none,
// and the location was parsed from its S3 URL.
func jobUploadLocation(job *restore.Job) (bucket, prefix, uploadID string, err error) {
	// The URL may be a --dataset-id restore's s3://bucket/prefix.
	if bucket, _, err = parseS3URL(job.S3URL); err != nil {
		return "", "", "", fmt.Errorf("invalid S3 URL in job: %w", err)
	}
	prefix, uploadID = job.Prefix, job.UploadID
	if job.Bucket != "" {
		bucket = job.Bucket
	}
	return bucket, prefix, uploadID, nil
}

// downloadFailed is what job's download does when its restore returns err
// before it wrote anything or as it fails, and the error the download
// returns. #915: a refusal a flag lifts writes nothing; the job is left ready
// to retry with --overwrite or --skip-existing (or, #1433,
// --newest-name-wins, or, #1972, --keep-copy) rather than marked failed.
// #2017 review round 2: a bad --keep-copy is a usage error. Anything else
// marks the job failed.
//
// #2128 review: two files at one path only by an answer assumed because a
// probe of the destination failed (unprobed), as on a destination briefly
// full or read-only, leave the job ready too, and the error, which names
// the probe's, says to download it again once the destination can be
// written, or to another destination (#2128 delta review, nit: some probes
// always fail, such as GetShortPathName on some shares). The retrieval is paid for, and its restored copies expire, so a
// failed job would throw away a download that can still be made.
func downloadFailed(store *restore.Store, job *restore.Job, err error) error {
	if unprobed(err) {
		err = fmt.Errorf("%w; download it again once the destination can be written, or to another destination with --output", err)
	}
	if unprobed(err) || errors.Is(err, manifest.ErrExistingFiles) || errors.Is(err, manifest.ErrSupersededNames) ||
		errors.Is(err, manifest.ErrTwoCopies) || errors.Is(err, manifest.ErrKeepCopy) {
		job.Status = restore.JobStatusReady
		return savedAs(store, job, keepCopyUsage(err))
	}
	job.Status = restore.JobStatusFailed
	job.Error = err.Error()
	return savedAs(store, job, fmt.Errorf("restore failed: %w", err))
}

// manifestLoadFailed is what job's download does when its manifest's load
// fails with err, and the error the download returns. Nothing was read: a
// manifest whose upload ID isn't the job's leaves the job ready for a run
// with --allow-relocated, which the error's hint names; anything else marks
// it failed.
func manifestLoadFailed(store *restore.Store, job *restore.Job, err error) error {
	var relocated *manifest.UploadIDMismatchError
	if errors.As(err, &relocated) {
		job.Status = restore.JobStatusReady
	} else {
		job.Status = restore.JobStatusFailed
		job.Error = err.Error()
	}
	return savedAs(store, job, fmt.Errorf("load manifest: %w", err))
}

// savedAs is err, the error job's download returns, once it has saved job
// as it now stands, or err and the save's error, when the save fails (#3170
// review, round 3): a job file its read refuses is kept as it is, with its
// way on, and a job its save couldn't write still holds the status it was
// saved with before, which the next download reads. Each is said, not
// dropped. errors.Is finds both errors in it.
func savedAs(store *restore.Store, job *restore.Job, err error) error {
	if serr := store.Save(job); serr != nil {
		return fmt.Errorf("%w (and the job couldn't be saved as %s: %w)", err, job.Status, serr)
	}
	return err
}

// jobOutputDir is where a job's download writes: override if given, else the
// saved directory, which is absolute (#917; restore.Store's read refuses a
// job that records a relative one, #3170). It never resolves a relative
// directory against the current one.
func jobOutputDir(job *restore.Job, override string) (string, error) {
	if override != "" {
		abs, err := filepath.Abs(override)
		if err != nil {
			return "", fmt.Errorf("resolve --output: %w", err)
		}
		return abs, nil
	}
	return job.OutputDir, nil
}
