package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// uploadJSONFlagHelp is the --json flag's help on upload and sync.
const uploadJSONFlagHelp = "Print one JSON result object on stdout when the run ends (progress and logs go to stderr)"

// uploadJSONHelp documents the --json result in upload's and sync's help.
const uploadJSONHelp = `
JSON output (--json):
  stdout is one JSON object, printed when the run ends; everything else goes
  to stderr. Fields: upload_id, bucket, prefix (with any writers/<id>/),
  manifest_key, files, bytes and chunks (what this upload's manifest records:
  the changed files only, for an incremental run), direct, storage_class
  (empty with auto_tier), skipped {symlinks, special}, and previous_upload_id
  for an incremental run. sync adds dataset_id and version, and deleted with
  --track-deletes. sync and upload --incremental add sync_type (full or
  incremental) when they have changes, and full_version_reason when they
  store a full version in place of one built on what is stored (upload's,
  in place of a chain with a version held rooted). When there is nothing to
  upload, upload_id is empty,
  unchanged is true, and direct is how the version it follows stores its
  files. When the upload --resume would resume already completed,
  already_completed is true, upload_id and manifest_key are that upload's, and
  files, bytes and chunks are 0: nothing was uploaded. A sync --dry-run sets
  dry_run, with or without changes; files and bytes are the changes it would
  upload, and direct is whether it would store them one object a file. On
  failure the object is {"error", "exit_code", "upload_id" once the run has
  one}, and the exit code is the same as without --json. A command line that
  can't be parsed, as one with an unknown flag or a flag value of the wrong
  type, prints its error on stderr only, and exits 2. A run that left out
  files that vanished, were replaced or changed while they were read stored
  and recorded the rest: its object is the result, with skipped_files [{path,
  reason (vanished, replaced or changed), detail}], error and exit_code 1.
  An upload --resume that found objects at keys a direct upload before
  v0.44.0 stored its files at, which no manifest names, keeps them, and adds
  legacy_kept {objects, bytes, by_class {<class>: {objects, bytes}},
  keys_file}: they stay billed until removed by hand. keys_file is omitted
  when the file of their keys couldn't be written. create upload --resume
  adds the same legacy_kept to its JSON line; sync doesn't resume, so it has
  none.
`

// uploadResult is the JSON document `upload --json` and `sync --json` print
// on stdout when they finish (#1279). Scripts read the new upload's ID from
// it instead of scraping the "Manifest uploaded: …" progress line.
type uploadResult struct {
	// UploadID is the upload this run wrote. It is empty when nothing was
	// uploaded (Unchanged, DryRun).
	UploadID string `json:"upload_id"`
	Bucket   string `json:"bucket"`
	// Prefix is the prefix the upload is under, including any writers/<id>/
	// segment.
	Prefix string `json:"prefix"`
	// ManifestKey is the key of the upload's final manifest (the encrypted
	// form under --encrypt-manifest). Empty when nothing was uploaded.
	ManifestKey string `json:"manifest_key"`
	// Files, Bytes and Chunks are what this upload's manifest records. For an
	// incremental upload or sync, that is the changed files only.
	Files  int64 `json:"files"`
	Bytes  int64 `json:"bytes"`
	Chunks int   `json:"chunks"`
	// Direct is true when the files were stored as one object each rather than
	// packed into chunks. With Unchanged it is how the version the run
	// follows stores its files, and with DryRun how the sync would store them
	// (#2320).
	Direct bool `json:"direct"`
	// StorageClass is the class the data was stored in. It is empty with
	// AutoTier, which picks a class per chunk (per file, in direct mode).
	StorageClass string         `json:"storage_class"`
	AutoTier     bool           `json:"auto_tier,omitempty"`
	Skipped      skippedEntries `json:"skipped"`

	// DatasetID and Version are the dataset version the run wrote (sync), or
	// the one that is still current (sync, Unchanged).
	DatasetID string `json:"dataset_id,omitempty"`
	Version   int    `json:"version,omitempty"`
	// PreviousUploadID is the upload this one follows, for an incremental run.
	PreviousUploadID string `json:"previous_upload_id,omitempty"`
	// SyncType is the kind of version a sync or an upload --incremental
	// with changes stored, or would store with DryRun: "incremental", built
	// on the version before it, or "full", which builds on nothing (#2483
	// review, nit 4; round 2, nit 2 for upload). Empty for an upload without
	// --incremental, and for a run with nothing to upload.
	SyncType string `json:"sync_type,omitempty"`
	// FullVersionReason says why a sync stored a full version though a
	// version of its source was stored: "--force", or the warning it printed
	// on stderr, as for a chain with a version held rooted (#2141) or with
	// chunks it doesn't build on (#1012). For upload --incremental, the
	// warning it printed for the full version it stores in place of a chain
	// with a version held rooted. Empty for any other run.
	FullVersionReason string `json:"full_version_reason,omitempty"`
	// Deleted counts the deletions a sync recorded (with --track-deletes).
	Deleted int `json:"deleted,omitempty"`
	// Unchanged is true when there was nothing to upload, so no upload was
	// made.
	Unchanged bool `json:"unchanged,omitempty"`
	// DryRun is true for `sync --dry-run`: nothing was uploaded.
	DryRun bool `json:"dry_run,omitempty"`
	// AlreadyCompleted is true when the upload `upload --resume` would
	// resume had completed (#1786 review round 2): nothing was uploaded.
	AlreadyCompleted bool `json:"already_completed,omitempty"`

	// SkippedFiles are the files the run left out because they vanished,
	// were replaced, or changed while they were read (#1766). It stored and
	// recorded the rest, and its manifest doesn't list them. Error and
	// ExitCode are then set, as the run exits 1.
	SkippedFiles []pipeline.SkippedFile `json:"skipped_files,omitempty"`
	// SkippedSteps are the steps the run was asked for that a signal stopped
	// it before, once the upload was stored and its cost recorded, each by
	// its flag: --dvc-auto and --generate-dvc-files (#2754 review, round 3,
	// 4). Error and ExitCode are then set, as the run exits 1.
	SkippedSteps []string `json:"skipped_steps,omitempty"`
	Error        string   `json:"error,omitempty"`
	ExitCode     int      `json:"exit_code,omitempty"`

	// LegacyKept is what a resume kept under its upload at keys a direct
	// upload before v0.44.0 stored its files at, which no manifest names
	// (#2312). nil when it kept none.
	LegacyKept *legacyKeptJSON `json:"legacy_kept,omitempty"`
}

// skippedEntries counts the entries the scan left out: they are not stored.
type skippedEntries struct {
	Symlinks int64 `json:"symlinks"`
	// Special counts FIFOs, sockets and device nodes.
	Special int64 `json:"special"`
	// RestoreTemps counts the regular files left out for their names, those
	// of a stopped restore's temporary files, each of which the run named on
	// stderr (manifest.IsRestoreTempName, #2660).
	RestoreTemps int64 `json:"restore_temp_files"`
}

// uploadErrorResult is what `upload --json` and `sync --json` print on stdout
// when they fail. The exit code is the same as without --json.
type uploadErrorResult struct {
	Error    string `json:"error"`
	ExitCode int    `json:"exit_code"`
	// UploadID is set once the run has one: an interrupted or failed upload
	// can be resumed by it.
	UploadID string `json:"upload_id,omitempty"`
}

// setFromPipeline fills the fields the pipeline knows after a successful run.
func (r *uploadResult) setFromPipeline(pipe *pipeline.Pipeline, result *pipeline.Result, encryptManifest bool) {
	r.UploadID = result.UploadID
	r.Files, r.Bytes = result.TotalFiles, result.TotalBytes
	if m := pipe.GetManifest(); m != nil {
		r.Files, r.Bytes, r.Chunks = m.TotalFiles, m.TotalBytes, len(m.Chunks)
	}
	r.Direct = pipe.UsedDirectUpload()
	r.Skipped.Symlinks, r.Skipped.Special = pipe.SkippedEntries()
	r.Skipped.RestoreTemps = pipe.SkippedRestoreTemps() // #2660
	r.ManifestKey = finalManifestKey(r.Prefix, r.UploadID, encryptManifest)
	r.LegacyKept = legacyKeptOf(result.LegacyKept) // #2312
}

// setCompleted fills the result of a resume that found its upload, done,
// already completed. Nothing was uploaded, so the counts stay 0.
func (r *uploadResult) setCompleted(done *pipeline.CompletedUploadError) {
	r.UploadID, r.ManifestKey, r.AlreadyCompleted = done.UploadID, done.Key, true
}

// syncDryRunDirect is the direct field of a sync --dry-run that would upload
// changed, files under absPath (#2320): whether the sync would store them one
// object a file. It said false of every dry run. The pipeline config is the
// sync's own as far as the transfer mode goes, so the choice is the
// pipeline's: an incremental keeps the mode of the version it follows,
// parent, and a full version takes what the files, the chunk-only flags and
// --encrypt-manifest make it. It walks nothing in S3. With no files to
// upload, only deletions to record, the version stores none, so it is false,
// as the sync's own result says.
func syncDryRunDirect(ctx context.Context, absPath string, changed []manifest.FileInfo, excludes []string,
	parent *manifest.Manifest, chunkFlags []string, encryptManifest bool) bool {
	if len(changed) == 0 {
		return false
	}
	files := make([]string, 0, len(changed))
	for _, f := range changed {
		files = append(files, f.Path)
	}
	cfg := newSyncPipelineConfig(syncPipelineParams{
		sourcePath:      absPath,
		includeFiles:    files,
		excludePatterns: excludes,
		enc:             syncEncryption{encryptManifest: encryptManifest},
		chunkFlags:      chunkFlags,
		parentMode:      parentTransferMode(parent),
	})
	direct, err := pipeline.PlanDirectUpload(ctx, cfg, absPath)
	return err == nil && direct
}

// finalManifestKey is the key the final manifest of uploadID is written to.
func finalManifestKey(prefix, uploadID string, encrypted bool) string {
	name := manifest.ManifestFileNameGZ
	if encrypted {
		name = manifest.EncryptedManifestFileNameGZ
	}
	return manifest.UploadKey(prefix, uploadID, name)
}

// runWithJSONResult runs run for a --json upload or sync: everything the run
// prints goes to stderr, and stdout gets one JSON document when it returns,
// result's value on success or an uploadErrorResult on failure (#1279). The
// returned error is run's, so the exit code is unchanged.
//
// upload, sync and pkg/pipeline print progress with fmt.Printf in about a
// hundred places, so rather than thread a writer through each of them, the
// run sees stderr as its stdout: os.Stdout and the command's out writer both
// point at stderr until run returns. A print added later is then on stderr
// too, not in the JSON. The logger is pointed at stderr as well, and left
// there, so the error line main logs after a failure isn't on stdout either
// (#894 makes stderr the logger's writer for every command).
func runWithJSONResult(cmd *cobra.Command, result *uploadResult, run func() error) error {
	setupLogging(cmd.ErrOrStderr())
	stdout := cmd.OutOrStdout()
	err := func() error {
		realStdout := os.Stdout
		os.Stdout = os.Stderr
		cmd.SetOut(cmd.ErrOrStderr())
		// #1341: restored by defer, so a panic in run can't leave the process's
		// stdout pointing at stderr.
		defer func() {
			cmd.SetOut(stdout)
			os.Stdout = realStdout
		}()
		return run()
	}()

	// #1766: a run that left files out wrote its manifest, so its object is
	// the result, which names them, with the error it exits with. #2754
	// review, round 3, 4: so is one a signal stopped before steps it was
	// asked for.
	var left *pipeline.SkippedFilesError
	var steps *skippedStepsError
	leftOut, stopped := errors.As(err, &left), errors.As(err, &steps)
	if (leftOut || stopped) && result.UploadID != "" {
		if leftOut {
			result.SkippedFiles = left.Files
		}
		if stopped {
			result.SkippedSteps = steps.Steps
		}
		result.Error, result.ExitCode = err.Error(), ExitCode(err)
	} else if err != nil {
		writeJSONError(stdout, err, result.UploadID)
		return err
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if encErr := enc.Encode(result); encErr != nil {
		return fmt.Errorf("write the JSON result: %w", encErr)
	}
	return err
}

// reportJSONUsageErrors makes upload --json and sync --json, the commands
// below root whose --json flag is uploadJSONFlagHelp's, print the
// uploadErrorResult of an error raised before their run (#2320): an
// argument count their Args refuses, or one of root's PersistentPreRunE, as a
// config file that can't be read or an unknown --context. They printed
// nothing on stdout, though uploadJSONHelp says a failure prints the object.
// Each error is still returned as it was, so the exit code is unchanged.
//
// A command line cobra can't parse fails before this: pflag stops at the
// flag it can't parse and doesn't read the rest, so whether --json was
// passed isn't known. uploadJSONHelp says so.
func reportJSONUsageErrors(root *cobra.Command) {
	for _, c := range root.Commands() {
		if f := c.Flags().Lookup("json"); f == nil || f.Usage != uploadJSONFlagHelp || c.Args == nil {
			continue
		}
		args := c.Args
		c.Args = func(cmd *cobra.Command, a []string) error {
			return reportJSONError(cmd, args(cmd, a))
		}
	}
	if pre := root.PersistentPreRunE; pre != nil {
		root.PersistentPreRunE = func(cmd *cobra.Command, a []string) error {
			return reportJSONError(cmd, pre(cmd, a))
		}
	}
}

// reportJSONError prints err's uploadErrorResult on cmd's stdout when cmd
// is upload or sync run with --json, and returns err.
func reportJSONError(cmd *cobra.Command, err error) error {
	if err == nil {
		return nil
	}
	if f := cmd.Flags().Lookup("json"); f != nil && f.Usage == uploadJSONFlagHelp && f.Value.String() == "true" {
		writeJSONError(cmd.OutOrStdout(), err, "")
	}
	return err
}

// writeJSONError prints err as an uploadErrorResult. uploadID is used when err
// doesn't name an upload itself.
func writeJSONError(w io.Writer, err error, uploadID string) {
	var interrupted *InterruptedError
	if errors.As(err, &interrupted) && interrupted.UploadID != "" {
		uploadID = interrupted.UploadID
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(uploadErrorResult{Error: err.Error(), ExitCode: ExitCode(err), UploadID: uploadID})
}
