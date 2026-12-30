package pipeline

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// DefaultFrameSize is the upload command's --frame-size default (16 MiB). A
// resume from a state that predates recorded settings uses it (#1011).
const DefaultFrameSize int64 = 16 << 20

// MinFrameSize is the smallest frame size but 0 (#1627): 64 KiB. upload's
// --frame-size is 0 (no frame index) or at least MinFrameSize, and a resume
// of a state that records a smaller size frames at DefaultFrameSize (#2100).
const MinFrameSize int64 = 64 << 10

// NewUploadState returns the local resume state (#119) for an upload run with
// config, including the settings `cargoship resume` needs to rebuild the same
// upload (#1011).
func NewUploadState(config *PipelineConfig) *resume.UploadState {
	now := time.Now()
	state := &resume.UploadState{
		UploadID:        config.UploadID,
		StartTime:       now,
		LastSave:        now,
		SourceDir:       config.SourcePath,
		Bucket:          config.S3Bucket,
		Prefix:          config.S3Prefix,
		Region:          config.S3Region,
		StorageClass:    config.S3StorageClass,
		KMSKeyID:        config.KMSKeyID,
		EncryptManifest: config.EncryptManifest,
		ChunkSizeMB:     config.ForceChunkSizeMB,
		ChunkSizeFixed:  config.ForceChunkSizeMB > 0, // #1492
		ShardCount:      config.ShardCount,
		Settings:        UploadSettingsFromConfig(config),
	}
	if config.ShardCount > 0 {
		state.Shards = make([]resume.ShardState, config.ShardCount)
		for i := range state.Shards {
			state.Shards[i] = resume.ShardState{ShardID: i}
		}
	}
	return state
}

// UploadSettingsFromConfig records the settings of config that a resumed upload
// must reproduce (#1011). Slices and maps are copied.
func UploadSettingsFromConfig(config *PipelineConfig) *resume.UploadSettings {
	s := &resume.UploadSettings{
		FileChecksums:        config.FileChecksums,
		FrameSize:            config.FrameSize,
		CompressionLevel:     config.CompressionLevel,
		ShardStrategy:        config.ShardStrategy,
		ExcludePatterns:      slices.Clone(config.ExcludePatterns),
		IncludeOnlyFiles:     slices.Clone(config.IncludeOnlyFiles),
		SyncType:             config.SyncType,
		PreviousUploadID:     config.PreviousUploadID,
		DeletedPaths:         slices.Clone(config.DeletedPaths),
		TrackDeletes:         cloneBool(config.TrackDeletes),    // #1757
		AllowEmptySource:     config.AllowEmptySource,           // #1959 review round 2
		MaxDeletePercent:     config.MaxDeletePercent,           // #1959 review round 2
		Replaces:             config.Replaces,                   // #1890 review round 3
		NotBefore:            config.NotBefore,                  // #3053
		AllowMixedRoots:      cloneBool(config.AllowMixedRoots), // #1827
		DatasetID:            config.DatasetID,
		VersionOrdinal:       config.VersionOrdinal,
		Cycle:                config.SyncCycle,
		WriterID:             config.WriterID,
		SourceLink:           config.SourceLink, // #1359
		ProjectID:            config.ProjectID,
		Tags:                 maps.Clone(config.Tags),
		EnableDeduplication:  config.EnableDeduplication,
		TagChunks:            config.TagChunks,
		TierChunkingStrategy: config.TierChunkingStrategy,
		GitMetadata:          cloneGitMetadata(config.GitMetadataData), // #2202
		DVCPipeline:          cloneDVCPipeline(config.DVCPipelineData),
	}
	if ts := config.TierSelector; ts != nil && ts.Enabled {
		s.Tier = &resume.TierSettings{
			HotDays:         ts.HotDays,
			ColdDays:        ts.ColdDays,
			ArchiveDays:     ts.ArchiveDays,
			MaxTier:         string(ts.MaxTier),
			DefaultClass:    string(ts.DefaultClass),
			FallbackToMtime: ts.FallbackToMtime,
		}
	}
	return s
}

// ApplyUploadSettings sets the resumable settings of config from s (#1011). A
// nil s comes from a state saved before settings were recorded; it applies the
// upload command's defaults instead of Go zero values: per-file checksums on
// and DefaultFrameSize frames. The frame size is ResumeFrameSize's, and warn,
// which may be nil, gets its warning. `cargoship resume` and
// `create upload --resume` call it.
func ApplyUploadSettings(config *PipelineConfig, s *resume.UploadSettings, warn io.Writer) {
	if s == nil {
		config.FileChecksums = true
		config.FrameSize = DefaultFrameSize
		return
	}
	config.FileChecksums = s.FileChecksums
	config.FrameSize = ResumeFrameSize(config.ResumeUploadID, s.FrameSize, warn)
	config.CompressionLevel = s.CompressionLevel
	config.ShardStrategy = s.ShardStrategy
	config.ExcludePatterns = slices.Clone(s.ExcludePatterns)
	config.IncludeOnlyFiles = slices.Clone(s.IncludeOnlyFiles)
	config.SyncType = s.SyncType
	config.PreviousUploadID = s.PreviousUploadID
	config.DeletedPaths = slices.Clone(s.DeletedPaths)
	config.TrackDeletes = cloneBool(s.TrackDeletes)       // #1757
	config.AllowEmptySource = s.AllowEmptySource          // #1959 review round 2
	config.MaxDeletePercent = s.MaxDeletePercent          // #1959 review round 2
	config.Replaces = s.Replaces                          // #1890 review round 3
	config.NotBefore = s.NotBefore                        // #3053
	config.AllowMixedRoots = cloneBool(s.AllowMixedRoots) // #1827
	config.DatasetID = s.DatasetID
	config.VersionOrdinal = s.VersionOrdinal
	config.SyncCycle = s.Cycle
	config.WriterID = s.WriterID
	config.SourceLink = s.SourceLink // #1359
	config.ProjectID = s.ProjectID
	config.Tags = maps.Clone(s.Tags)
	config.EnableDeduplication = s.EnableDeduplication
	config.TagChunks = s.TagChunks
	config.TierChunkingStrategy = s.TierChunkingStrategy
	config.GitMetadataData = cloneGitMetadata(s.GitMetadata) // #2202
	config.DVCPipelineData = cloneDVCPipeline(s.DVCPipeline)
	KeepTransferMode(config, s.TransferMode) // #1282
	config.TierSelector = nil
	if t := s.Tier; t != nil {
		config.TierSelector = &StorageTierSelector{
			Enabled:         true,
			HotDays:         t.HotDays,
			ColdDays:        t.ColdDays,
			ArchiveDays:     t.ArchiveDays,
			MaxTier:         types.StorageClass(t.MaxTier),
			DefaultClass:    types.StorageClass(t.DefaultClass),
			FallbackToMtime: t.FallbackToMtime,
		}
	}
}

// ResumeFrameSize returns the frame size a resume of upload id frames the
// chunks it stores at, recorded being the one the upload's state records:
// recorded, or DefaultFrameSize for a size below MinFrameSize but 0, of which
// warn, when not nil, gets one warning that names both sizes (#2100). A state
// saved by v0.51.1 or earlier can record one, as --frame-size took any size
// until #1627: `--frame-size 16`, meant as MiB, framed every 16 bytes, and its
// resume did too. Every resume frames so (ApplyUploadSettings, and since
// #2386 `upload --resume`), so none frames at a size --frame-size refuses.
func ResumeFrameSize(id string, recorded int64, warn io.Writer) int64 {
	if recorded <= 0 || recorded >= MinFrameSize {
		return recorded
	}
	if warn != nil { // #2100 review
		_, _ = fmt.Fprintf(warn, "⚠️  Warning: upload %s's state records a frame size of %d bytes, below the %d KiB "+
			"minimum (#1627), so this resume frames the chunks it stores at %d MiB (%d bytes), the default; the "+
			"chunks already stored keep their frames\n",
			id, recorded, MinFrameSize>>10, DefaultFrameSize>>20, DefaultFrameSize)
	}
	return DefaultFrameSize
}

// KeepRecordedProvenance gives config, the pipeline of `upload --resume`, the
// --git-metadata and --dvc-stage provenance state's upload recorded (#2202),
// where this run extracted none because the flags weren't given again. An
// extraction that fails refuses the run before it gets here (#2317). The
// pipeline embeds it only as it finalizes the manifest, so the partial
// manifest has none, and the resume wrote a manifest with neither. A run given the flags again keeps what it extracted now, as
// `upload --resume` takes its settings from its flags. state may be nil, and
// a state saved before v0.53.0 records neither.
func KeepRecordedProvenance(config *PipelineConfig, state *resume.UploadState) {
	if state == nil || state.Settings == nil {
		return
	}
	if config.GitMetadataData == nil {
		config.GitMetadataData = cloneGitMetadata(state.Settings.GitMetadata)
	}
	if config.DVCPipelineData == nil {
		config.DVCPipelineData = cloneDVCPipeline(state.Settings.DVCPipeline)
	}
}

// cloneGitMetadata returns a copy of g, nil for nil.
func cloneGitMetadata(g *manifest.GitMetadata) *manifest.GitMetadata {
	if g == nil {
		return nil
	}
	c := *g
	return &c
}

// cloneDVCPipeline returns a copy of d, with its own slices and map of
// params, whose values are shared; nil for nil.
func cloneDVCPipeline(d *manifest.DVCPipeline) *manifest.DVCPipeline {
	if d == nil {
		return nil
	}
	c := *d
	c.Deps, c.Outputs, c.Params = slices.Clone(d.Deps), slices.Clone(d.Outputs), maps.Clone(d.Params)
	return &c
}

// KeepRecordedAccesses makes sel, the tier selector of a resume of state's
// upload, tier each file the upload's first run tiered by the access time that
// run recorded for it (#1825), while the file is the one the record was made
// of and wasn't modified after that run started (#1835 review). It sets the
// records and their bound together, from state, so that no resume path loads
// one without the other: create upload --resume loaded the records with no
// bound, and a record with no bound applies to no file (#1835 review round 4).
// A state that records none leaves sel with none. sel and state may be nil.
func KeepRecordedAccesses(sel *StorageTierSelector, state *resume.UploadState) {
	if sel == nil {
		return
	}
	sel.RecordedAccessTimes, sel.RecordedSince = nil, time.Time{}
	if state == nil || state.Settings == nil || state.Settings.Tier == nil {
		return
	}
	sel.RecordedAccessTimes = RecordedAccessesFrom(state.Settings.Tier.AccessRecords)
	sel.RecordedSince = state.StartTime
}

// keepStoredTransferMode makes a resumed upload store its files the way the
// objects its partial manifest m records were stored: in chunks when m records
// a chunk, directly when it records a stored file and no chunk (#1338). A
// resume state saved before #1282 records no transfer mode, so the resume chose
// again, and a choice the other way orphaned every object the interrupted run
// had stored: no file of the final manifest pointed at them, so they were
// billed, never restored, and never named by `delete`. When the state records
// the mode, it agrees with m and this changes nothing. An --encrypt-manifest
// upload stays chunked whatever m records (#1037).
func keepStoredTransferMode(config *PipelineConfig, m *manifest.Manifest) {
	if m == nil || config.EncryptManifest {
		return
	}
	if len(m.Chunks) > 0 {
		KeepTransferMode(config, resume.TransferModeChunked)
		return
	}
	for _, f := range m.Files {
		if f.S3Key != "" {
			KeepTransferMode(config, resume.TransferModeDirect)
			return
		}
	}
}

// KeepTransferMode makes config's upload store its files in mode, the transfer
// mode the interrupted upload recorded (resume.TransferModeDirect or
// resume.TransferModeChunked), whatever the automatic choice would be (#1282).
// An empty mode, from a state saved before it was recorded, changes nothing.
func KeepTransferMode(config *PipelineConfig, mode string) {
	switch mode {
	case resume.TransferModeChunked:
		RequireChunkedUpload(config)
	case resume.TransferModeDirect:
		config.EnableDirectUpload = true
	default:
		return
	}
	config.transferModeKept = true
}

// listObjectsAPI is the S3 call keepListedTransferMode makes.
type listObjectsAPI interface {
	ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
}

// keepListedTransferMode makes a resumed upload store its files the way the
// objects already under it were stored, when nothing else says (#1359): the
// resume state records no transfer mode, as every state v0.46.0 and earlier
// saved, and nothing stored is recorded, as when the run was interrupted while
// its first PUT was in flight. That PUT can still have stored its object, and
// a resume that chose the other mode orphaned it. ListedTransferMode finds
// it. Finding neither mode, or both, or failing to list, changes nothing, so
// the resume chooses as before. An --encrypt-manifest upload stays chunked
// whatever is listed (#1037).
//
// #1856 review round 1: a caller that listed the upload already hands the
// mode it found in (KeepListedTransferMode), and it isn't listed again.
func keepListedTransferMode(ctx context.Context, client listObjectsAPI, config *PipelineConfig, uploadID string) {
	if config.transferModeKept || config.transferModeListed || config.EncryptManifest {
		return
	}
	mode, err := ListedTransferMode(ctx, client, config.S3Bucket, config.S3Prefix, uploadID)
	if err != nil {
		_, _ = fmt.Fprintf(termsafe.Stderr(), "Warning: could not list upload %s to find how its files are stored (%v); choosing the transfer mode afresh\n",
			uploadID, err)
		return
	}
	keepListedMode(config, uploadID, mode)
}

// KeepListedTransferMode makes config's resume of upload uploadID keep mode,
// what ListedTransferMode found for it, as the pipeline keeps the mode it
// lists (keepListedTransferMode), and the pipeline doesn't list the upload
// again (#1856 review round 1). `create upload --resume` lists it to judge
// its chunk flags, and a second listing could find another mode: a burst of
// 503s that used up the first one's retries, then a listing that succeeded,
// resumed direct an upload the flags had been judged against as chunked. An
// empty mode, for neither or both, leaves the choice to the pipeline, as a
// listing that finds it does.
func KeepListedTransferMode(config *PipelineConfig, uploadID, mode string) {
	config.transferModeListed = true
	if config.transferModeKept || config.EncryptManifest {
		return
	}
	keepListedMode(config, uploadID, mode)
}

// keepListedMode keeps mode, the mode a listing of upload uploadID found, and
// says so.
func keepListedMode(config *PipelineConfig, uploadID, mode string) {
	var how string
	switch mode {
	case resume.TransferModeDirect:
		how = "stores each file as its own object"
	case resume.TransferModeChunked:
		how = "packs its files into chunks"
	default:
		return
	}
	KeepTransferMode(config, mode)
	if !config.Quiet {
		termsafe.Printf("📦 Upload %s %s; the resume keeps that\n", uploadID, how)
	}
}

// ListedTransferMode returns how upload uploadID, under bucket and prefix,
// stores the objects one ListObjectsV2 of its keys finds (#1359): direct
// (resume.TransferModeDirect) for objects under files/ alone, chunked
// (resume.TransferModeChunked) for objects under shard-N/ alone, and "" for
// neither or both. A resume that has nothing else to go by keeps it
// (keepListedTransferMode), so `create upload --resume` refuses chunk flags
// for an upload it lists as direct (#1856), and hands the pipeline the mode
// it found (KeepListedTransferMode).
//
// #2095 item 3: a direct run before #2052 stored its files under the prefix
// path.Join cleaned (x/y/uploads/<id>/files/… under x//y), apart from the
// upload's root, and one stopped before its first partial-manifest save left
// nothing there: it was found neither, and the resume chose afresh. A root
// that shows neither lists the upload's files/ root under the prefix cleaned
// too (manifest.CleanedFilesRoot), for one object, and an object there is
// direct; a listing of it that fails is returned, as the root's is. A root
// that shows chunks is chunked as before: the chunked uploaders store chunks
// under the prefix as typed.
//
// #2403 review round 5, nit 2: the keys are asked for URL-encoded, and
// decoded, as the stored-object checks ask for them (listStoredSizes). One
// file named with a character XML 1.0 can't carry, such as U+0001, failed a
// plain listing, as the SDK can't parse S3's answer: `create upload
// --resume` with chunk flags then exited 1, and the pipeline chose the mode
// afresh. A key that doesn't decode is taken as it is (#2403 review round 6,
// nit 2), as s3list takes every listing's since #2610. The page
// is asked for at S3's default of 1000 keys, by name, so it reads as the one
// page it is. #1856's harness (failModeListings, in
// create_resume_listed_direct_1856_integration_test.go) tells this listing
// from the stored-object checks' by that MaxKeys: change it there too.
func ListedTransferMode(ctx context.Context, client listObjectsAPI, bucket, prefix, uploadID string) (string, error) {
	base := manifest.UploadKey(prefix, uploadID, "")
	out, err := s3list.ListObjectsV2(ctx, client, &s3.ListObjectsV2Input{
		Bucket: aws.String(bucket), Prefix: aws.String(base), MaxKeys: aws.Int32(1000),
	})
	if err != nil {
		return "", err
	}
	var direct, chunked bool
	for _, k := range listedKeys(out) {
		rel := strings.TrimPrefix(k, base)
		switch {
		case strings.HasPrefix(rel, "files/"):
			direct = true
		case strings.HasPrefix(rel, "shard-"):
			chunked = true
		}
	}
	if cleaned := manifest.CleanedFilesRoot(prefix, uploadID); cleaned != "" && !direct && !chunked {
		out, err := s3list.ListObjectsV2(ctx, client, &s3.ListObjectsV2Input{
			Bucket: aws.String(bucket), Prefix: aws.String(cleaned), MaxKeys: aws.Int32(1),
		})
		if err != nil {
			return "", fmt.Errorf("list s3://%s/%s: %w", bucket, cleaned, err)
		}
		direct = len(out.Contents) > 0
	}
	switch {
	case direct && !chunked:
		return resume.TransferModeDirect, nil
	case chunked && !direct:
		return resume.TransferModeChunked, nil
	}
	return "", nil
}

// listedKeys are the keys of out, a page of a ListObjectsV2 s3list made,
// which decoded them. #2403 review round 6, nit 2: S3 encodes "%" as "%25",
// so a key that doesn't decode is one a store that echoes the encoding
// didn't encode, and s3list takes it as it is, with its files/ or shard-
// marker. Passed over, it lost the only sign of a direct upload, or took an
// upload that shows both kinds for a chunked one.
func listedKeys(out *s3.ListObjectsV2Output) []string {
	keys := make([]string, 0, len(out.Contents))
	for _, o := range out.Contents {
		keys = append(keys, aws.ToString(o.Key))
	}
	return keys
}

// cloneBool copies p, so the state and the config don't share it.
func cloneBool(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
