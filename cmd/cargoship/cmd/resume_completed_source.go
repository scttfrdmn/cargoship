package cmd

import (
	"context"
	"fmt"
	"io"
	"maps"
	"path"
	"strings"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/config"
	"github.com/scttfrdmn/cargoship/pkg/encryption"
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
// local resume state, for its exclude patterns; nil without one. It returns
// the final manifest too, as stored, for what the upload was stored with.
func completedChange(ctx context.Context, store syncManifestStore, done *pipeline.CompletedUploadError,
	state *resume.UploadState, absPath string) (sourceChange, *manifest.Manifest, error) {
	stored, err := storedFinal(ctx, store, done)
	if err != nil {
		return sourceChange{}, nil, fmt.Errorf("whether %s changed since upload %s completed can't be told: its final "+
			"manifest can't be read: %w", absPath, done.UploadID, err)
	}
	m := stored
	incremental := m.PreviousManifestID != ""
	if incremental {
		if m, err = manifest.ResolveEffective(ctx, m, store.fetcherFor(m)); err != nil {
			return sourceChange{}, nil, fmt.Errorf("whether %s changed since upload %s completed can't be told: the "+
				"versions it builds on can't be read: %w", absPath, done.UploadID, err)
		}
	}
	var excludes []string
	if state != nil && state.Settings != nil {
		excludes = state.Settings.ExcludePatterns
	}
	change, err := changeSince(m, absPath, excludes, !incremental)
	if err != nil {
		return sourceChange{}, nil, fmt.Errorf("whether %s changed since upload %s completed can't be told: %w", absPath,
			done.UploadID, err)
	}
	return change, stored, nil
}

// storedFinal reads done's final manifest from store, as it is stored: the
// encrypted form first when that is the one the resume found.
func storedFinal(ctx context.Context, store syncManifestStore, done *pipeline.CompletedUploadError) (*manifest.Manifest, error) {
	m, _, err := store.readVersion(ctx, done.UploadID, strings.HasPrefix(path.Base(done.Key), "manifest.encrypted."))
	return m, err
}

// completedHolds are the checks settleCompleted makes of a run that found its
// upload completed, given the upload's final manifest as stored, and how it
// records the upload. Any may be nil.
type completedHolds struct {
	// record records the upload's cost when nothing did (recordFoundCompleted,
	// #1934). It runs before either check: the upload is stored whatever the
	// run does next.
	record func(stored *manifest.Manifest)
	// unchanged holds a run whose source is unchanged since, which has
	// nothing to do, to what the upload was stored with (completedKept,
	// #1786 review round 4).
	unchanged func(stored *manifest.Manifest) error
	// superseding holds the new upload a run whose source changed since
	// starts to the encryption the upload was stored with (supersedeEncryption,
	// round 7). It runs before the upload's local resume state is removed, so
	// a refusal leaves the state, and the same command is refused again.
	superseding func(stored *manifest.Manifest) error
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
// holds.unchanged: the checks that hold the run to the upload as it was
// stored (completedKept). A refusal from it is returned, and the state stays
// marked completed. A new upload, once the source changed, takes the run's
// own flags, so it doesn't run then. Round 7: but before the state goes, the
// new upload is held to the upload's encryption (holds.superseding).
//
// state is nil when this machine has no local resume state of the upload
// (#1786 review round 7, I3): create upload --resume of an upload another
// host ran, or after `resume clean`. A changed source is then a new upload
// too. It was an error that said to run the command again, which failed the
// same way every time.
func settleCompleted(ctx context.Context, out, warn io.Writer, store syncManifestStore, done *pipeline.CompletedUploadError,
	state *resume.UploadState, absPath string, holds completedHolds) (bool, error) {
	change, stored, err := completedChange(ctx, store, done, state, absPath)
	if err != nil {
		return false, err
	}
	if holds.record != nil {
		holds.record(stored)
	}
	if change.any() {
		if holds.superseding != nil {
			if err := holds.superseding(stored); err != nil {
				return false, err
			}
		}
		return false, supersedeCompleted(warn, done, absPath, change, state != nil)
	}
	if holds.unchanged != nil {
		if err := holds.unchanged(stored); err != nil {
			return false, err
		}
	}
	reportCompleted(out, warn, done)
	_, _ = fmt.Fprintf(out, "   %s is unchanged since, so there is nothing to upload.\n", absPath)
	return true, nil
}

// recordFoundCompleted records the cost of upload id, which a run found
// stored, when nothing recorded it (#1934). Its run lost the response to the
// write of its final manifest, and to every retry, so it failed before it
// recorded anything, and the resume, or the next cycle, that found the upload
// stored recorded nothing either: the upload accrued no cost at all.
//
// It records an upload this machine ran, while its local resume state is
// there: a run that completes removes its state before it records, and a run
// on another host is that host's to record. And only while the budget ledger
// has no entry of the upload, so it records once: the next resume, or the
// next cycle, finds the entry. stored reads the upload's final manifest, and
// is called only then.
//
// The record is c, as the run would make it for an upload it stored
// (recordCompletedCost): its region, tags and location. Its project is the
// one the upload's state records, as every resume records it (#1896's
// resumeProject), with the --tag values it records (resumeTags, #1957 review
// round 3), or else c's. The upload's storage class is its state's,
// and its size what its files hold, as a resume records it
// (resumedUploadBytes), in the objects its manifest names (manifestObjects),
// each billed at its class's minimum where the manifest gives its size
// (manifestSmall, #2275).
// Its accrual entry books it from when the upload's first run started, as a
// resume's record books what the interrupted runs stored (#2199).
// The manifest doesn't record which class each object is in, so an
// --auto-tier upload is recorded in the class it was started with. mgr is the
// run's manager, nil to load one; a run's is read again first (#1951
// review). Best-effort, as every record is: a failure is a warning on warn,
// and so is a state that can't be read.
//
// #2880 review, round 5: it reports whether a record counts the upload
// once it returns: the ledger's entry of it, or the record it made.
func recordFoundCompleted(ctx context.Context, warn io.Writer, mgr *cost.Manager, id string,
	stored func() (*manifest.Manifest, error), c completedCost) (rec cost.UploadRecord, fresh bool) {
	state, err := resume.LoadState(id)
	switch {
	case err == nil:
		// The design call on #1951 and #1957: under the project the upload
		// was started under. A `upload --resume --project Q` recorded it
		// under Q. #1957 review round 3: with the --tag values it was started
		// with, which follow the project (resumeTags). A resume without
		// --project recorded none, and one with another --tag its own.
		if s := state.Settings; s != nil && s.ProjectID != "" {
			c.projectID, c.tags = s.ProjectID, maps.Clone(s.Tags)
		}
	case !resume.StateExists(id):
		return cost.UploadRecord{}, false // none on this machine: another host's to record
	case c.projectID != "" || budgetStoreExists():
		// #1951 review: it returned with no word, as for no state.
		_, _ = fmt.Fprintf(warn, "⚠️  cost tracking skipped: upload %s is stored, and may be recorded nowhere, but its "+
			"local resume state, which records the class and project it was stored with, can't be read: %v. If nothing "+
			"recorded it: %s\n", id, err, cost.AdoptText(c.projectID, c.location, id, "")) // #3013
		return cost.UploadRecord{}, false
	default:
		return cost.UploadRecord{}, false
	}
	if c.projectID == "" && !budgetStoreExists() {
		return cost.UploadRecord{}, false
	}
	if mgr == nil {
		if mgr, err = loadCostManager(ctx); err != nil {
			_, _ = fmt.Fprintf(warn, "⚠️  cost tracking skipped: %v\n", err)
			return cost.UploadRecord{}, false
		}
	} else if err := mgr.Reload(); err != nil {
		// #1951 review: a ghostship agent keeps one manager for every cycle
		// (ghostship_run.go), and its ledger is as fresh as its last save or
		// gate, which a cycle with no changes makes neither of. A resume or a
		// `budget reconcile --adopt` can have recorded the upload since, and
		// the next cycle recorded it again.
		_, _ = fmt.Fprintf(warn, "⚠️  cost tracking skipped: upload %s is stored, and may be recorded nowhere, but the "+
			"budget store can't be read again to tell: %v\n", id, err)
		return cost.UploadRecord{}, false
	}
	if ledgerHasUpload(mgr, id) {
		return mgr.UploadRecord(c.projectID, id, c.location), false
	}
	m, err := stored()
	if err != nil {
		_, _ = fmt.Fprintf(warn, "⚠️  cost tracking skipped: nothing recorded the cost of upload %s, which is stored, and "+
			"its final manifest can't be read to record it: %v. Once it can be: %s\n", id, err,
			cost.AdoptText(c.projectID, c.location, id, "")) // #3013
		return cost.UploadRecord{}, false
	}
	c.uploadID, c.usage = id, nil
	if state.StorageClass != "" {
		c.storageClass = state.StorageClass
	}
	c.bytes, c.stored, c.objects = resumedUploadBytes(m, state.TotalBytes), manifest.UploadStoredBytes(m), manifestObjects(m) // #1702
	// #2275: and the objects under 128 KB, where m gives each one's size, so
	// each is billed at its class's minimum, as S3 bills it. It was billed
	// on their average size, which bills a mix of sizes low.
	c.usage = []cost.ClassUsage{{StorageClass: cargoconfig.StorageClass(c.storageClass), SizeBytes: c.bytes,
		StoredBytes: c.stored, Objects: c.objects, Small: manifestSmall(m)}}
	// #2199: runs before this one stored all of it, from when the first
	// started, which errs high by what the later ones stored. Booked from
	// now, none of its storage until now was. #3011 review, round 3: and
	// from no later than when c's hold's gate counted it from, the
	// reservation the interrupted run left (resumedRun.from), with no start
	// saved too: booked from the record then, the window's total dropped
	// as the record released the reservation. And from no later than m's
	// CreatedAt, when its first run began, which a resume keeps
	// (manifest.NewBuilderFromExisting): a run that holds no gate yet, or
	// none of its upload's, has only that where the state saved no start,
	// or a later one, and booked the upload from the record, or from then.
	since := state.StartTime
	if at := m.CreatedAt; !at.IsZero() && (since.IsZero() || at.Before(since)) {
		since = at
	}
	c.resumed = &resumedRun{since: since, state: state, whole: true}
	c.location = foundLocation(c.location, m)
	if recordCompletedCost(ctx, warn, mgr, c) != costRecorded {
		return cost.UploadRecord{}, false
	}
	return mgr.UploadRecord(c.projectID, id, c.location), true
}

// ledgerHasUpload reports whether mgr's budget ledger, as it last read it,
// has an entry of upload id.
func ledgerHasUpload(mgr *cost.Manager, id string) bool {
	for _, en := range mgr.AccrualLedger().Entries {
		if en.UploadID == id {
			return true
		}
	}
	return false
}

// ledgerRecords reports whether the budget ledger mgr reads, read again,
// has an entry of upload id, which another run completed, and recorded, as
// this one ran (#2880 review, round 5). A ledger that can't be read again
// is warned of on warn, and counts nothing. A nil mgr counts nothing.
func ledgerRecord(warn io.Writer, mgr *cost.Manager, project, id, location string) cost.UploadRecord {
	if mgr == nil {
		return cost.UploadRecord{}
	}
	if err := mgr.Reload(); err != nil {
		_, _ = fmt.Fprintf(warn, "⚠️  budget check: whether a record counts upload %s can't be told, as the budget "+
			"store can't be read again: %v\n", id, err)
		return cost.UploadRecord{}
	}
	return mgr.UploadRecord(project, id, location)
}

// foundLocation is location, where a run found upload m stored, as the
// record of it (recordFoundCompleted) keeps it in its accrual entry: as m's
// prefix spells it when m records "/p" or "/p/" (manifest.IsRootedPrefix), the
// prefix a release before v0.44.0 recorded for s3://b//p, and location is
// s3://b/p. Such an upload, of a v0.44.0–v0.51.1 resume of that release's
// state whose final manifest's response was lost, has its data under
// /p/uploads/<id>/, and the entry's location, s3://b//p, is what tells
// `budget reconcile` to look there once that manifest is gone (#2141,
// rootedEntries). Every comparison of locations is in cost.UploadLocation's
// form, so the entry is matched as one at s3://b/p is. #2581 review, N2: it
// judges m by its keys too, as reconcile does (rootedKeyOf): one that
// records a chunk or file key under a rooted root of the upload
// (reconcileRootedRoots), whatever prefix it records, is kept at s3://b//p.
func foundLocation(location string, m *manifest.Manifest) string {
	bucket, prefix, err := cost.ParseLocation(location)
	switch {
	case err != nil || prefix == "":
		return location
	case manifest.IsRootedPrefix(m.Prefix) && manifest.NormalizePrefix(m.Prefix) == prefix:
		return "s3://" + bucket + "/" + m.Prefix
	case rootedKeyOf(m, bucket, reconcileRootedRoots(prefix, m.UploadID)) != "":
		return "s3://" + bucket + "//" + prefix
	}
	return location
}

// manifestObjects is how many data objects m's upload stores: one per file
// key of a direct upload (DirectObjects), else one per chunk.
func manifestObjects(m *manifest.Manifest) int64 {
	if n, _ := m.DirectObjects(); n > 0 {
		return int64(n)
	}
	return int64(max(m.TotalChunks, len(m.Chunks)))
}

// manifestSmall is, of the data objects m's upload stores (manifestObjects),
// those under 128 KB, at what S3 stores of each (#2275): a direct upload's
// files, one object a key at its file's size, as DirectObjects counts them,
// and a chunked upload's chunks, each at its object's size where m proves it
// (manifest.StoredChunkSize). nil where m doesn't give each one's size: a
// chunk whose size it doesn't prove, or one it doesn't list (TotalChunks),
// whose record is then billed on its objects' average size, as before, and
// an upload of no objects.
func manifestSmall(m *manifest.Manifest) *pricingfallback.SmallObjects {
	var s pricingfallback.SmallObjects
	var objects int
	if m.IsDirectUpload() {
		seen := make(map[string]bool, len(m.Files))
		for i := range m.Files {
			f := &m.Files[i]
			if f.S3Key == "" || seen[f.S3Key] {
				continue
			}
			seen[f.S3Key] = true
			objects++
			s.Add(f.Size)
		}
	} else {
		if len(m.Chunks) < m.TotalChunks {
			return nil
		}
		for i := range m.Chunks {
			n := manifest.StoredChunkSize(&m.Chunks[i], m.Version)
			if n <= 0 {
				return nil
			}
			objects++
			s.Add(n)
		}
	}
	if objects == 0 {
		return nil
	}
	return &s
}

// recordBuiltOn is recordFoundCompleted for version id under store, which a
// sync or a cycle builds on: a version a run of it stored, whose response to
// its manifest's write was lost, is recorded once (#1934). The next run found
// it stored, built on it, and recorded nothing, as it records only what it
// stores itself.
func recordBuiltOn(ctx context.Context, warn io.Writer, mgr *cost.Manager, store syncManifestStore, id string,
	c completedCost) {
	recordFoundCompleted(ctx, warn, mgr, id, func() (*manifest.Manifest, error) {
		m, _, err := store.readVersion(ctx, id, false)
		return m, err
	}, c)
}

// recordCompleted is completedHolds.record for a run whose record is c, with
// mgr, nil to load one (recordFoundCompleted).
func recordCompleted(ctx context.Context, warn io.Writer, mgr *cost.Manager, done *pipeline.CompletedUploadError,
	c completedCost) func(*manifest.Manifest) {
	return func(stored *manifest.Manifest) {
		recordFoundCompleted(ctx, warn, mgr, done.UploadID, func() (*manifest.Manifest, error) { return stored, nil }, c)
	}
}

// recordCompletedBounded is recordCompleted by a manager of the record's
// own, loaded under the store context a record's own manager is loaded
// under (costRecordContexts), so on an s3:// store its calls are bounded by
// costRecordBound, as each record of an upload a command stored is
// (#2992). `create upload --resume` and `upload --resume` made it under the
// command's context, which nothing times out, so an s3:// budget store that
// took its save and never answered held the run, with no word, until it was
// killed. A local store's reads and writes take no context, so on a local or
// NFS store they aren't cut short, as no record's are. The record's live
// prices are asked under ctx, as every record's are, so what ends ctx ends
// them. Not by the gate's manager, which, should the source have changed
// since, the new upload's gate and record use after it. A manager is loaded
// only for an upload this machine has a resume state of, which a record may
// count: one with a project, or a budget store (recordFoundCompleted).
func recordCompletedBounded(ctx context.Context, warn io.Writer, done *pipeline.CompletedUploadError,
	c completedCost) func(*manifest.Manifest) {
	return func(stored *manifest.Manifest) {
		var mgr *cost.Manager
		if resume.StateExists(done.UploadID) && (c.projectID != "" || budgetStoreExists()) {
			store, _, end := costRecordContexts(ctx)
			defer end()
			var err error
			if mgr, err = loadCostManager(store); err != nil {
				_, _ = fmt.Fprintf(warn, "⚠️  cost tracking skipped: %v\n", err)
				return
			}
		}
		recordCompleted(ctx, warn, mgr, done, c)(stored)
	}
}

// completedKept holds an `upload --resume` of state's upload, which a resume
// found completed with its source unchanged since, to what the upload was
// stored with, as a resume of it is held (settleResume, keptOnResume), asked
// being the run's flags. It checks the key the upload was started with
// against security.require_encryption (requireStartedEncryption), and the
// encryption the flags ask for (resumeEncryption, #1786 review round 4). It
// also checks the storage class and the --tier-* settings, --auto-tier
// included (resumeStorageClass, resumeTierSettings, round 5), #1896, the
// project (resumeProject), and #1957 review round 3, the --tag values
// (resumeTags), and #2313 review, the --tag-chunks, --enable-dedup and
// --no-file-checksums it was stored with (resumeStoreSettings). Each refuses
// with exit 2, in the words a resume of an unfinished upload gets.
//
// Round 3 checked none of them before it said there was nothing to upload. So
// `--kms-key-id K` on a completed plaintext upload, or `--storage-class
// GLACIER` on a STANDARD one, exited 0, and nothing said its data isn't under
// K or in GLACIER. Before round 3 the resume was refused for each. The flags
// that only shape how a run writes (the transfer mode, the shard count, the
// other chunk flags) aren't checked: there is nothing to write, and they don't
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
	if err == nil {
		// #1896: and the project the upload was started under, which its cost
		// is recorded under, as a resume of an unfinished upload keeps it.
		_, err = resumeProject(state, asked.project, asked.changed("project"), asked.restart())
	}
	if err == nil {
		// #1957 review round 3: and the --tag values it was started with,
		// which label that record.
		_, err = resumeTags(state, asked.tags, asked.changed("tag"), asked.restart())
	}
	if err == nil {
		// #2313 review: and how its data was stored: tagged for a lifecycle
		// rule, deduplicated, with per-file checksums. A --tag-chunks on a
		// completed untagged upload said there was nothing to upload, and
		// none of its chunks is tagged.
		_, err = resumeStoreSettings(state, asked.store, asked.changed, asked.restart())
	}
	if err != nil && answered {
		return fmt.Errorf("%w. Answering no to the prompt starts a new upload instead", err)
	}
	return err
}

// uploadCompletedHolds are the checks of an `upload --resume` of state's
// upload, which a resume found completed (done) under prefix, asked being the
// run's flags: completedKept while absPath is unchanged since, and the
// encryption the upload was stored with for the new upload once it changed
// (supersedeEncryption, #1786 review round 7). answered is as for
// completedKept.
func uploadCompletedHolds(settings *config.FileSettings, done *pipeline.CompletedUploadError, state *resume.UploadState,
	asked resumeAsked, prefix, absPath string, answered bool) completedHolds {
	return completedHolds{
		unchanged: func(*manifest.Manifest) error { return completedKept(settings, state, asked, answered) },
		superseding: func(stored *manifest.Manifest) error {
			was := storedEncryption(done, prefix, stored, state)
			return supersedeEncryption(was, startedKey(was, state), asked.encryption, "", absPath, answered)
		},
	}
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
	change, _, err := completedChange(ctx, store, done, state, absPath)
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
// source find the upload completed again. hadState is false when this machine
// had none (#1786 review round 7, I3).
func supersedeCompleted(warn io.Writer, done *pipeline.CompletedUploadError, absPath string, change sourceChange,
	hadState bool) error {
	if !hadState {
		_, _ = fmt.Fprintf(warn, "--resume: upload %s already completed, and %s changed since (%s): starting a new "+
			"upload.\n", done.UploadID, absPath, change)
		return nil
	}
	if err := resume.DeleteState(done.UploadID); err != nil {
		return fmt.Errorf("upload %s already completed, and %s changed since (%s), but its local resume state couldn't "+
			"be removed to start a new upload: %w. Run the command without --resume to start one", done.UploadID, absPath,
			change, err)
	}
	_, _ = fmt.Fprintf(warn, "--resume: upload %s already completed, and %s changed since (%s): starting a new upload. "+
		"The completed upload's local resume state is removed.\n", done.UploadID, absPath, change)
	return nil
}

// storedEncryption is the encryption done's upload, which a resume found
// completed under prefix, was stored with: what its final manifest, stored,
// records, and what its local resume state records, nil without one. Either
// saying it is encrypted is taken, so a record the other lacks never reads as
// plaintext.
func storedEncryption(done *pipeline.CompletedUploadError, prefix string, stored *manifest.Manifest,
	state *resume.UploadState) *resume.UploadState {
	was := &resume.UploadState{UploadID: done.UploadID, Bucket: done.Bucket, Prefix: prefix,
		EncryptManifest: strings.HasPrefix(path.Base(done.Key), "manifest.encrypted.")}
	if stored != nil && stored.Encryption != nil {
		was.KMSKeyID = stored.Encryption.DataKMSKeyID
		was.EncryptManifest = was.EncryptManifest || stored.Encryption.ManifestEncrypted
	}
	if state != nil {
		if was.KMSKeyID == "" {
			was.KMSKeyID = state.KMSKeyID
		}
		was.EncryptManifest = was.EncryptManifest || state.EncryptManifest
	}
	return was
}

// startedKey returns the KMS key a refusal of the new upload that supersedes
// was's upload may name as the one to pass (#2844): was's key, when state,
// this machine's local resume state of the upload, records it too, as this
// machine started the upload under it. "" otherwise: was's key is then what
// the upload's final manifest records alone, which whoever stored that
// manifest chose, and nothing shows the upload's data stored under it.
func startedKey(was, state *resume.UploadState) string {
	if state != nil && encryption.SameKey(state.KMSKeyID, was.KMSKeyID) {
		return was.KMSKeyID
	}
	return ""
}

// supersedeEncryption holds the new upload that a resume of was's upload
// starts, having found it completed with absPath changed since
// (settleCompleted), to the encryption was records (#1786 review round 7,
// I2). A resume of an unfinished upload takes the key and --encrypt-manifest
// it started with (#913, #1527), so --resume is relied on to keep them. The
// new upload took only this run's flags, so a run that named none stored the
// changed source, and a manifest that lists every file's path, in plaintext,
// and said only that it started a new upload. It is refused with exit 2 now
// when was had a KMS key or --encrypt-manifest and the run names no
// encryption (round 8 widens this to any run that stores less, below). A run
// without --resume is the run's own choice. storage.kms_key_id in the config
// file keeps the data under a key, all an upload with a key and no
// --encrypt-manifest had. f are the run's encryption flags; by is
// resumeByCreate for create upload, which takes no --encrypt-manifest, so its
// new upload of an --encrypt-manifest upload would always write the manifest
// in plaintext, and is refused whatever the flags. The refusal names
// `cargoship upload`, which takes it.
//
// Round 7b: a run that names a key and not --encrypt-manifest, of an
// --encrypt-manifest upload, would write the manifest in plaintext too, so it
// is refused, naming the flag. answered is set when the user answered "yes"
// at the resume prompt, passing no --resume: the refusal says "resuming", and
// that answering no starts the new upload.
//
// Round 8: every run that would store less encryption than was is refused,
// whatever it passes: the data with no key, or the manifest in plaintext.
// --kms-key-id "" and --encrypt-manifest=false let it through, so a keyed
// upload's successor stored its data with no key. They are refused, as a
// resume of an unfinished upload refuses them (#1527); the way to store less
// is a run without --resume, which the refusal names. Only a key, from
// --kms-key-id or the config file, keeps the data under one, and only
// --encrypt-manifest the manifest encrypted. Another key, with
// --encrypt-manifest kept, is no downgrade.
//
// #2844: named is the key the refusal may name as was's (startedKey); ""
// names none, and the refusal names KEY, the key the upload's data is stored
// under, in its place. was's key, from the final manifest's content, was named
// whatever stored that manifest, and an operator who passed it stored the new
// upload under a key whoever stored the manifest chose.
func supersedeEncryption(was *resume.UploadState, named string, f encryptionFlags, by, absPath string,
	answered bool) error {
	if was.KMSKeyID == "" && !was.EncryptManifest {
		return nil
	}
	starts, without := "--resume starts", "run the command without --resume"
	if answered {
		starts, without = "resuming it starts", "answer no to the prompt"
	}
	described, unshown := describeEncryption(was), ""
	if was.KMSKeyID != "" && named == "" {
		described = "a KMS key"
		if was.EncryptManifest {
			described += " and an encrypted manifest"
		}
		unshown = ". " + unshownKeyAdvice("KEY is", "its final manifest",
			"this machine's resume state of the upload doesn't record it")
	}
	what := fmt.Sprintf("upload %s already completed, stored with %s, and %s changed since, so %s a new upload",
		was.UploadID, described, absPath, starts)
	if by == resumeByCreate {
		switch {
		case was.EncryptManifest:
			return fmt.Errorf("%w: %s, whose manifest, which lists every file's path, create upload would write in "+
				"plaintext: it takes no --encrypt-manifest. Run `cargoship upload %s %s --kms-key-id %s "+
				"--encrypt-manifest` to store it encrypted as the completed upload is, or create upload without --resume "+
				"to start a new upload with a plaintext manifest%s", ErrUsage, what, shellArg(absPath),
				shellArg("s3://"+was.Bucket+"/"+was.Prefix), shellArg(keyOrPlaceholder(named)), unshown)
		case f.kmsKeyID != "":
			return nil
		}
		names := "names no KMS key for it"
		if f.keySet {
			names = `passes --kms-key-id ""`
		}
		return fmt.Errorf("%w: %s, and this run %s, so it would be stored without one. Pass --kms-key-id %s to "+
			"store it encrypted as before, or %s to start an unencrypted new upload%s",
			ErrUsage, what, names, keyOrPlaceholder(named), without, unshown)
	}
	// What the run would store less of, the flags that keep it, and the flags
	// the run passes that ask for less.
	var dropped, pass, asks []string
	if was.KMSKeyID != "" && f.kmsKeyID == "" {
		dropped, pass = append(dropped, "without a KMS key"), append(pass, "--kms-key-id "+keyOrPlaceholder(named))
		if f.keySet {
			asks = append(asks, `passes --kms-key-id ""`)
		}
	}
	if was.EncryptManifest && !f.encryptManifest {
		dropped = append(dropped, "with its manifest, which lists every file's path, in plaintext")
		if len(pass) == 0 && f.kmsKeyID == "" {
			pass = append(pass, "--kms-key-id "+keyOrPlaceholder(named))
		}
		pass = append(pass, "--encrypt-manifest")
		if f.manifestSet {
			asks = append(asks, "passes --encrypt-manifest=false")
		}
	}
	if len(dropped) == 0 {
		return nil
	}
	if f.kmsKeyID == "" && !f.keySet && len(asks) > 0 {
		// #1895 review round 2: --encrypt-manifest=false isn't why there is no
		// key, so the run names none too. It read "passes
		// --encrypt-manifest=false, so it would be stored without a KMS key".
		asks = append([]string{"names no KMS key"}, asks...)
	}
	names := "names no encryption for it"
	switch {
	case len(asks) > 0:
		names = strings.Join(asks, " and ")
	case f.kmsKeyID != "":
		names = "names no --encrypt-manifest"
	}
	result := "an unencrypted new upload"
	if f.kmsKeyID != "" {
		result, unshown = "a new upload with a plaintext manifest", "" // it names no KEY to pass
	}
	return fmt.Errorf("%w: %s, and this run %s, so it would be stored %s. Pass %s to store it encrypted as "+
		"before, or %s to start %s%s", ErrUsage, what, names, strings.Join(dropped, " and "), strings.Join(pass, " "),
		without, result, unshown)
}

// keyOrPlaceholder is key, or KEY when it is empty, for a command to suggest.
func keyOrPlaceholder(key string) string {
	if key == "" {
		return "KEY"
	}
	return key
}
