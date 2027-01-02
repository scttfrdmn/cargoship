package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// fixTheReadAndRun is the step a refused read of a version ends with: to
// fix it and run by again, unless the format floor refused it (#3166 review
// round 10, rule H), whose refusal gives its way on, and fixing the read is
// none.
func fixTheReadAndRun(err error, by string) string {
	if floor.Refused(err) {
		return ""
	}
	return fmt.Sprintf("; fix that and run %s again", by)
}

// replanResume sets the change set of cfg, the resume of state's interrupted
// upload, to what an uninterrupted run of the source as it is now would store
// (#1959 review round 1, F1): the files to upload (IncludeOnlyFiles) and, for
// a sync that tracks deletes, the paths to record deleted (DeletedPaths).
// `cargoship resume` and `create upload --resume` applied the change set the
// interrupted run had worked out (ApplyUploadSettings). A file renamed since
// was then left out under its old name, as one the source no longer has, and
// not stored under its new one, so the dataset held its content under
// neither. `upload --resume --incremental` works its change set out again,
// from its --prev-manifest (planIncrementalFrom); these resumes now do too,
// from the version the upload builds on, read from the destination.
//
//   - A full version stores every file the source has: its change set is
//     cleared, so the scan takes the whole tree, as a full run's does.
//   - A version built on another is planned against that version's chain as
//     `upload --incremental` plans it. A file the interrupted plan had that
//     the source still has stays in, so a change only `sync --checksum`
//     found isn't lost. With TrackDeletes, the deletions are what the sync
//     would record now (manifest.ComputeDelta), and they replace the ones
//     the partial manifest records (ResumeReplanned, round 2): a deletion
//     undone since isn't recorded, and one made since is.
//   - When the version it builds on can't be read, the resume is refused,
//     naming that version, and stores nothing.
//   - When the plan has no file to store, the resume is refused, and keeps
//     its state: the files it was storing are gone from the source, which is
//     what a volume that isn't mounted looks like. An empty change set would
//     make the pipeline store every file.
//   - #2197: the plan leaves out what the sync's exclude patterns match, as
//     its scan does; deletedSince applies them too.
//   - Round 2: deletions the sync's guard refuses (manifest.DeletionGuard),
//     with the guard its state saved (resumeGuard), refuse the resume, and
//     it keeps its state.
//
// root is the source root the run scans, way how past a refusal.
//
// #2363 review 2: judged is the version resumeGuards judged, which the plan
// and the deletions are worked out on: read again, the version planned on
// was one no guard judged. It is read here only when the role couldn't read
// it there, which resumeGuards warned of.
//
// #2620 review: given is the trust resumeGuards was given, which the chain
// below that version is judged with here too (resumedParentCheck). Without
// it, `cargoship resume --trust-manifest-key K1` judged v1, sealed under K1,
// as trusted, and then refused v0 below it, also sealed under K1: the plan
// fell back to v1's own files, with a warning, and stored again the files
// unchanged since v0.
func replanResume(ctx context.Context, warn io.Writer, client *s3.Client, readKMS *kms.Client,
	state *resume.UploadState, cfg *pipeline.PipelineConfig, root string, way incrementalWay, judged judgedVersion,
	given prevFile) error {
	s := state.Settings
	if s == nil {
		return nil
	}
	if s.PreviousUploadID == "" {
		cfg.IncludeOnlyFiles = nil
		return nil
	}
	id := s.PreviousUploadID
	store := syncManifestStore{s3: client, kms: readKMS, bucket: state.Bucket, prefix: state.Prefix,
		parent: resumedParentCheck(warn, state, given)} // #2363, #2620 review
	prev, read := judged.m, judged.src
	if prev == nil || prev.UploadID != id {
		var err error
		if prev, read, err = store.readVersion(ctx, id, state.EncryptManifest); err != nil {
			return fmt.Errorf("resume refused: upload %s is a version of upload %s, and a resume works out again what "+
				"it stores, against that version's files, but upload %s's manifest can't be read: %w. Nothing was "+
				"stored%s", state.UploadID, id, id, err, fixTheReadAndRun(err, way.by))
		}
	}
	fetch := store.fetcherFor(prev)
	plan, err := planIncrementalExcluding(ctx, warn, prev, root, s.ExcludePatterns, fetch,
		func(context.Context, *manifest.Manifest) error {
			return nil // resumeGuards judged it, as every resume's
		})
	if err != nil {
		return fmt.Errorf("resume refused: %w", err)
	}
	if plan, err = trustChainPlan(ctx, warn, plan, root, fetch, func(cctx context.Context, p *incrementalPlan) error {
		src := manifest.ManifestSource{}
		if p.prev == prev {
			src = read // judged as read, not read again
		}
		if _, err := store.guardedChainRead(cctx, p.prev, src, way.chain()); err != nil {
			if errors.As(err, new(*rootedChainError)) { // #2139 review H1
				return fmt.Errorf("%w. To back up this source, %s", err, way.full())
			}
			return err
		}
		return chainSkipsStored(cctx, client, state.Bucket, state.Prefix, p)
	}); err != nil {
		return fmt.Errorf("resume refused: %w", err)
	}
	files := keptPlanned(plan.files, s.IncludeOnlyFiles, root)
	var gone *sinceDeletions
	if tracksDeletes(s) {
		if gone, err = deletedSince(ctx, prev, fetch, root, s.ExcludePatterns); err != nil {
			return fmt.Errorf("resume refused: upload %s tracks deletes, and what was deleted since upload %s can't be "+
				"worked out: %w. Nothing was stored", state.UploadID, id, err)
		}
	}
	if len(files) == 0 {
		return &nothingLeftError{uploadID: state.UploadID, prevUploadID: id, root: root,
			planned: len(s.IncludeOnlyFiles), upload: uploadURL(state.Bucket, state.Prefix, state.UploadID),
			again: way.again(state.UploadID), gone: len(gone.list()), cycle: s.Cycle}
	}
	if gone != nil {
		if err := gone.check(resumeGuard(state), root); err != nil {
			var over *manifest.DeletionCapError
			if errors.As(err, &over) && !over.Full && over.LastScanRecord == "" {
				return &deletionsOverCapError{err: over, uploadID: state.UploadID, prevUploadID: id,
					upload: uploadURL(state.Bucket, state.Prefix, state.UploadID), again: way.again(state.UploadID),
					cycle: s.Cycle, unsaved: s.TrackDeletes == nil}
			}
			return fmt.Errorf("resume refused: %w. A resume holds the deletions it works out again to the guard the "+
				"sync ran with; nothing was stored or deleted, and the resume state is kept", err)
		}
	}
	deleted := gone.list()
	if !slices.Equal(files, sortedCopy(s.IncludeOnlyFiles)) || !slices.Equal(deleted, sortedCopy(s.DeletedPaths)) {
		_, _ = fmt.Fprintf(warn, "📝 %s changed since upload %s was interrupted: it now stores %d %s, and records %d %s "+
			"deleted, as a run of the source as it is now would (it was %d and %d)\n", root, state.UploadID,
			len(files), plural(len(files), "file", "files"), len(deleted), plural(len(deleted), "path", "paths"),
			len(s.IncludeOnlyFiles), len(s.DeletedPaths))
	}
	cfg.IncludeOnlyFiles, cfg.DeletedPaths, cfg.ResumeReplanned = files, deleted, true
	return nil
}

// tracksDeletes reports whether the upload whose settings s are records the
// files deleted since the version it builds on: a sync's with
// --track-deletes. A state saved before v0.52.0 records no TrackDeletes; one
// that records deletions is such a sync's, and a resume that works them out
// again would drop them otherwise (#1959 review round 2).
func tracksDeletes(s *resume.UploadSettings) bool {
	if s.TrackDeletes != nil {
		return *s.TrackDeletes
	}
	return len(s.DeletedPaths) > 0
}

// resumeGuard is the deletion guard of the sync whose upload state resumes
// (#1959 review round 2), as the state saved it; a state saved before v0.52.0
// saved none, and gets the default. A resume takes no guard flags, so its
// refusals say the guard is set on a new run, once the upload's state is
// removed.
func resumeGuard(state *resume.UploadState) manifest.DeletionGuard {
	s := state.Settings
	empty, most := "--allow-empty-source", "--max-delete-percent"
	if s.Cycle == resume.CycleGhostship {
		empty = "--allow-empty-source (allow_empty_source in a watch path's config)"
		most = "--max-delete-percent (max_delete_percent in a watch path's config)"
	}
	on := fmt.Sprintf(" on a new run, once `cargoship resume clean %s` removes this upload's resume state",
		shellArg(state.UploadID))
	return manifest.DeletionGuard{AllowEmptySource: s.AllowEmptySource, MaxDeletePercent: s.MaxDeletePercent,
		EmptySourceOptIn: empty + on, MaxDeleteOptIn: most + on}
}

// keptPlanned is planned, the files a plan made now stores, with those of
// before, the interrupted run's plan, that are still regular files under
// root, sorted. A plan made now compares by size and modification time, or
// by the MD5 a version records, and so misses a change that only `sync
// --checksum` found; the interrupted run may have stored that file, and left
// out, it would be dropped from the version and its stored copy deleted.
func keptPlanned(planned, before []string, root string) []string {
	set := make(map[string]bool, len(planned)+len(before))
	for _, f := range planned {
		set[f] = true
	}
	for _, f := range before {
		if set[f] {
			continue
		}
		if fi, err := os.Lstat(filepath.Join(root, f)); err == nil && fi.Mode().IsRegular() {
			set[f] = true
		}
	}
	out := make([]string, 0, len(set))
	for f := range set {
		out = append(out, f)
	}
	slices.Sort(out)
	return out
}

// sinceDeletions is what a sync of a source that tracks deletes would record
// deleted on a version (deletedSince).
type sinceDeletions struct {
	paths   []string // sorted
	scanned int      // the files the scan found
	merged  *manifest.Manifest
	delta   *manifest.DeltaResult
}

// list returns the paths, nil for a nil d.
func (d *sinceDeletions) list() []string {
	if d == nil {
		return nil
	}
	return d.paths
}

// check is guard's refusal of the deletions of a sync of root, as sync
// checks them (#1450), or nil.
func (d *sinceDeletions) check(guard manifest.DeletionGuard, root string) error {
	return guard.Check(root, d.scanned, d.merged, d.delta)
}

// deletedSince returns the deletions a sync of root that tracks deletes
// would record on prev: the files prev's chain, merged as a restore merges
// it, has and the tree doesn't (manifest.ComputeDelta, as sync works them
// out).
func deletedSince(ctx context.Context, prev *manifest.Manifest, fetch manifest.ChainFetcher, root string,
	excludes []string) (*sinceDeletions, error) {
	merged, err := manifest.ResolveEffective(ctx, prev, fetch)
	if err != nil {
		return nil, fmt.Errorf("read the versions upload %s builds on: %w", prev.UploadID, err)
	}
	tree, err := manifest.ScanLocalTree(root, excludes)
	if err != nil {
		return nil, fmt.Errorf("scan %s: %w", root, err)
	}
	delta, err := manifest.ComputeDelta(tree.Files, merged, &manifest.SyncOptions{TrackDeletes: true,
		SkippedPaths: tree.SkippedPaths})
	if err != nil {
		return nil, fmt.Errorf("compare %s with upload %s: %w", root, prev.UploadID, err)
	}
	return &sinceDeletions{paths: sortedCopy(delta.Deleted), scanned: len(tree.Files), merged: merged, delta: delta}, nil
}

// sortedCopy returns a sorted copy of s, nil for an empty s.
func sortedCopy(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	out := slices.Clone(s)
	slices.Sort(out)
	return out
}

// nothingLeftError refuses the resume of an incremental upload whose plan,
// made again (replanResume), has no file to store (#1959 review round 1): none
// of the planned files the interrupted run was storing is in the source, and
// nothing else in it changed since the version the upload builds on. That is
// what a volume that isn't mounted, or another directory, looks like, so the
// resume keeps its state and deletes nothing.
type nothingLeftError struct {
	uploadID, prevUploadID, root, upload string
	planned                              int
	// again is the command to run again once the source is right.
	again string
	// gone is how many files of the version it builds on a sync that tracks
	// deletes would record deleted (round 2), and cycle the command whose
	// cycle the upload is.
	gone  int
	cycle string
}

// Error says what the source lacks, and the two ways on.
func (e *nothingLeftError) Error() string {
	files := plural(e.planned, "file", "files")
	check := fmt.Sprintf("Check that the volume is mounted and that %s is the directory the upload is of, then run %s "+
		"again; nothing was stored or deleted, and the resume state is kept", e.root, e.again)
	if e.gone > 0 {
		return fmt.Sprintf("resume refused: none of the %d %s upload %s was storing is in %s now, and %d %s of upload "+
			"%s, the version it builds on, %s gone from it. %s. If those files really are gone, remove the upload's "+
			"resume state with `cargoship resume clean %s`, delete what it stored with `cargoship delete %s`, and run "+
			"%s again, which records them deleted", e.planned, files, e.uploadID, e.root, e.gone,
			plural(e.gone, "file", "files"), e.prevUploadID, plural(e.gone, "is", "are"), check, shellArg(e.uploadID),
			shellArg(e.upload),
			cycleName(e.cycle))
	}
	return fmt.Sprintf("resume refused: none of the %d %s upload %s was storing is in %s now, and nothing else in it has "+
		"changed since upload %s, the version it builds on. %s. If the source really is as it should be, the upload "+
		"has nothing left to store: remove its resume state with `cargoship resume clean %s`, and delete what it "+
		"stored with `cargoship delete %s`", e.planned, files, e.uploadID, e.root, e.prevUploadID, check,
		shellArg(e.uploadID), shellArg(e.upload))
}

// deletionsOverCapError refuses the resume of a sync's upload whose
// deletions, worked out again (replanResume), are over the cap the sync ran
// with (#1959 review round 2), or over the default for a state that records
// none, which it says (approval nit). It says how to go on either way (round 3):
// once the source is right, run the resume again; if the deletions are real,
// clear the upload away and run the sync again with a higher cap, since a
// resume takes no guard flags. It wraps the guard's error.
type deletionsOverCapError struct {
	err          *manifest.DeletionCapError
	uploadID     string
	prevUploadID string // the version it builds on
	upload       string // s3://bucket/prefix/uploads/<id>, for `cargoship delete`
	again        string // the command to run again (incrementalWay.again)
	cycle        string // the resume.UploadSettings.Cycle the state records
	// unsaved: the state was saved before v0.52.0, so it records no cap, and
	// the default applies (resumeGuard), whatever cap the sync ran with. A
	// sync's state saved since records TrackDeletes, so one without it is
	// such a state.
	unsaved bool
}

func (e *deletionsOverCapError) Error() string {
	c := e.err
	most := "--max-delete-percent"
	if e.cycle == resume.CycleGhostship {
		most += " (max_delete_percent in a watch path's config)"
	}
	limit := fmt.Sprintf("over the %d%% cap the sync ran with", c.MaxPercent)
	if e.unsaved {
		limit = fmt.Sprintf("over the default %d%% cap; a resume state saved before v0.52.0 doesn't record the cap "+
			"the sync ran with", c.MaxPercent)
	}
	return fmt.Sprintf("resume refused: upload %s would record %d of the %d files of upload %s, the version it builds "+
		"on, deleted (%d%%, %s). A source that is partly missing, such as a share "+
		"with a sub-mount gone, looks like a mass deletion, and a later dataset prune turns recorded deletions into "+
		"deleted data. Check the source, then run %s again; nothing was stored or deleted, and the resume state is "+
		"kept. If the deletions are real, remove the upload's resume state with `cargoship resume clean %s`, delete "+
		"what it stored with `cargoship delete %s` once nothing under it has been written for 15 minutes (delete "+
		"refuses sooner), and run %s again with a higher %s (100 turns the cap off), which records them deleted",
		e.uploadID, c.Deleted, c.PreviousFiles, e.prevUploadID, c.Percent(), limit, e.again, shellArg(e.uploadID),
		shellArg(e.upload),
		cycleName(e.cycle), most)
}

func (e *deletionsOverCapError) Unwrap() error { return e.err }

// again is the command to run again past a refusal of the resume of upload
// id that putting the source right lifts: for `cargoship resume`, with the
// trust flags it was given (#2620 review).
func (w incrementalWay) again(id string) string {
	switch w.by {
	case resumeByCommand:
		return "`cargoship resume " + shellArg(id) + w.flags + "`"
	case resumeByCreate:
		return "the same `cargoship create upload --resume` command"
	}
	return "the same `cargoship upload --resume --incremental` command"
}
