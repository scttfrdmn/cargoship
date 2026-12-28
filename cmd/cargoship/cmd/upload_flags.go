package cmd

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/spf13/cobra"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// tierMaxClasses are the classes --tier-max accepts (Issue #168).
var tierMaxClasses = map[string]types.StorageClass{
	"STANDARD":     types.StorageClassStandard,
	"STANDARD_IA":  types.StorageClassStandardIa,
	"GLACIER":      types.StorageClassGlacier,
	"DEEP_ARCHIVE": types.StorageClassDeepArchive,
}

// parseTierMax returns the class upload's --tier-max value s names, "" for an
// empty s. An unknown class is a usage error (#1348).
func parseTierMax(s string) (types.StorageClass, error) {
	if s == "" {
		return "", nil
	}
	c, ok := tierMaxClasses[strings.ToUpper(s)]
	if !ok {
		return "", fmt.Errorf("%w: invalid --tier-max %q (must be STANDARD, STANDARD_IA, GLACIER, or DEEP_ARCHIVE)", ErrUsage, s)
	}
	return c, nil
}

// parseUploadTags parses upload's --tag key=value flags (Issue #183). A tag
// without "=" is a usage error (#1348).
func parseUploadTags(tags []string) (map[string]string, error) {
	m := make(map[string]string, len(tags))
	for _, t := range tags {
		k, v, ok := strings.Cut(t, "=")
		if !ok {
			return nil, fmt.Errorf("%w: invalid --tag value %q: expected key=value", ErrUsage, t)
		}
		m[k] = v
	}
	return m, nil
}

// validateShardStrategy is pipeline.ValidateShardStrategy for a command's
// --shard-strategy, *name: an unknown strategy is a usage error (#1348). It
// lower-cases *name first, as --storage-class is read in any case (#2958: HASH
// was a usage error).
func validateShardStrategy(name *string) error {
	*name = strings.ToLower(*name)
	if err := pipeline.ValidateShardStrategy(*name); err != nil {
		return fmt.Errorf("%w: --shard-strategy: %w", ErrUsage, err)
	}
	return nil
}

// minFrameSize is the smallest --frame-size but 0 (#1627): 64 KiB. A resume
// of a state that records a smaller size frames at the default (#2100).
const minFrameSize = pipeline.MinFrameSize

// validateFrameSize checks --frame-size's value s, parsed to n bytes
// (#1627): 0 (no frame index), or at least 64 KiB. Only the largest value
// was bounded, so `--frame-size 16`, meant as MiB, framed every 16 bytes: 4
// MB of source became 256,684 frames, a compressed size 1.8 times the source
// and a 66 MB manifest. A smaller value is a usage error that suggests the
// MiB value s's number likely meant. Every command that takes --frame-size
// calls it; upload is the only one, and no config key sets the frame size.
func validateFrameSize(s string, n uint64) error {
	if n == 0 || n >= uint64(minFrameSize) {
		return nil
	}
	hint := "the default is 16MiB"
	num := strings.TrimSpace(strings.TrimRightFunc(strings.TrimSpace(s), unicode.IsLetter))
	if v, err := strconv.ParseFloat(num, 64); err == nil && v >= 1 && v <= 1024 {
		hint = "did you mean " + num + "MiB?"
	}
	return fmt.Errorf("%w: --frame-size %q is %d bytes, and a frame size is 0 (no frame index) or at least 64KiB; %s",
		ErrUsage, s, n, hint)
}

// chunkShapingFlags are upload's flags that act only on chunks. A direct-mode
// upload stores each file as its own object, so none of them applies (#1461).
var chunkShapingFlags = []string{"compression-level", "shard-count", "shard-strategy", "enable-dedup", "frame-size"}

// changedFlags returns, as --name, those of names that were set on cmd's
// command line. A boolean flag set to false asks for nothing, so it's left out.
func changedFlags(cmd *cobra.Command, names ...string) []string {
	var set []string
	for _, n := range names {
		f := cmd.Flags().Lookup(n)
		if f == nil || !f.Changed || (f.Value.Type() == "bool" && f.Value.String() == "false") {
			continue
		}
		set = append(set, "--"+n)
	}
	return set
}

// chunkFlagsNotice is the line a writer other than upload prints when chunk-only
// flags, flags, pack a tree into chunks that automatic direct mode would have
// stored as one object per file (#1647). It says what upload's does (#1461).
func chunkFlagsNotice(flags []string) string {
	return fmt.Sprintf("📦 %s %s chunks: packing every file into chunks, not direct objects\n",
		strings.Join(flags, ", "), shapesVerb(flags))
}

// chunkFlagsDeferredNotice is the line a writer prints when chunk-only flags
// are set on an incremental of a dataset whose versions store each file as
// its own object (#1798 review round 1). The incremental keeps that, so the
// flags apply from the dataset's next full version; how says how to make
// one, or is empty.
func chunkFlagsDeferredNotice(flags []string, how string) string {
	list := strings.Join(flags, ", ")
	applies := "applies"
	if len(flags) > 1 {
		applies = "apply"
	}
	return fmt.Sprintf("📦 %s %s chunks, but this dataset's versions store each file as its own object, and an "+
		"incremental keeps its dataset's transfer mode: %s %s from the next full version%s\n",
		list, shapesVerb(flags), list, applies, how)
}

// modeMixWarningPrefix starts a warning that a version mixes its dataset's
// transfer modes (encryptManifestModeNotice, incrementalModeMixNotice). It
// changes what `dataset prune` can do with the dataset, so a writer prints it
// on stderr even under --quiet, and a ghostship run cycle logs it at WARN and
// puts it in the heartbeat (#1854). The 📦 lines are notes, which --quiet
// hides.
const modeMixWarningPrefix = "⚠️  "

// encryptManifestModeNotice is the warning a writer prints when
// --encrypt-manifest is set on an incremental of a dataset whose versions
// store each file as its own object (#1798 review round 2). Direct mode can't
// hide the names an encrypted manifest hides (#1037), so this version packs
// into chunks, and the dataset mixes the two modes. `dataset prune` refuses a
// dataset that holds any version with an encrypted manifest, whatever it
// would keep, so no full version makes it prunable, and the line offers none
// (#1845 review).
func encryptManifestModeNotice() string {
	return modeMixWarningPrefix + "--encrypt-manifest packs every file into chunks, since an object per file " +
		"would be named by its path, but this dataset's versions store each file as its own object, so from this " +
		"version it mixes the two. `dataset prune` refuses a dataset that holds a version with an encrypted manifest, whatever it " +
		"would keep, so from this version on this dataset can't be pruned\n"
}

// encryptManifestPruneNotice is the warning a writer prints when
// --encrypt-manifest gives a dataset whose versions have plaintext manifests
// a version with an encrypted one in any other way (#1888): an incremental of
// a chunked dataset, a version that records only deletions, or a full version
// that stays in the dataset (#1454). `dataset prune` refuses the dataset from
// then on, so it is a warning, as encryptManifestModeNotice is (#1854).
func encryptManifestPruneNotice() string {
	return modeMixWarningPrefix + "--encrypt-manifest gives this dataset a version with an encrypted manifest, and " +
		"`dataset prune` refuses a dataset that holds one, whatever it would keep, so from this version on this " +
		"dataset can't be pruned\n"
}

// addedEncryptionNotice is encryptManifestPruneNotice for a version with an
// encrypted manifest (encryptManifest) written after prior, the version of
// its dataset it follows, when prior's manifest is plaintext, and "" when it
// isn't, or the version starts a dataset (prior is nil). modeNotice reports
// that the writer prints encryptManifestModeNotice for the version, which
// says as much.
func addedEncryptionNotice(prior *manifest.Manifest, encryptManifest, modeNotice bool) string {
	if !encryptManifest || modeNotice || prior == nil || (prior.Encryption != nil && prior.Encryption.ManifestEncrypted) {
		return ""
	}
	return encryptManifestPruneNotice()
}

// syncEncryptionNotice is addedEncryptionNotice for a sync or a ghostship run
// cycle. Its version follows previous, or, as a full version that continues
// the dataset (#1454), replaced, the version it replaces. syncModeNotice
// warns of an incremental of a direct dataset, unless the version records
// only deletions (deletionOnly), and so packs no file into chunks.
func syncEncryptionNotice(previous, replaced *manifest.Manifest, encryptManifest, deletionOnly bool) string {
	prior := previous
	if prior == nil {
		prior = replaced
	}
	return addedEncryptionNotice(prior, encryptManifest,
		!deletionOnly && parentTransferMode(previous) == resume.TransferModeDirect)
}

// keptEncryptionNotice is the warning of a sync's full version with a
// plaintext manifest that continues the dataset of replaced (#1454), among
// all, while the dataset holds a version with an encrypted manifest (#1888
// review round 2). `sync --force` is the way past refuseEncryptionDowngrade,
// but its version doesn't make the dataset prunable. "" otherwise.
//
// Round 3: delete refuses a version a newer one builds on, so they are named
// in the order to delete them, the highest ordinal first, since a version's
// exceeds that of the one it builds on. An upload ID doesn't give the order:
// those of one day sort by their random part. The list grows with the
// dataset, so it names at most manifest.MaxNamedSkipped and says how to find
// the rest: since #1937 `dataset versions` of where, the destination, marks
// them.
func keptEncryptionNotice(ctx context.Context, previous, replaced *manifest.Manifest, all []*manifest.Manifest,
	encryptManifest bool, where string) string {
	if encryptManifest || previous != nil {
		return ""
	}
	dataset, _, ok := manifest.NextFullVersion(ctx, replaced, all)
	if !ok {
		return ""
	}
	fetch := inMemoryFetch(all)
	var encrypted []*manifest.Manifest
	for _, m := range all {
		if m.Encryption == nil || !m.Encryption.ManifestEncrypted {
			continue
		}
		if id, err := manifest.DatasetIDOf(ctx, m, fetch); err == nil && id == dataset {
			encrypted = append(encrypted, m)
		}
	}
	if len(encrypted) == 0 {
		return ""
	}
	slices.SortFunc(encrypted, func(a, b *manifest.Manifest) int {
		if c := cmp.Compare(b.VersionOrdinal, a.VersionOrdinal); c != 0 {
			return c
		}
		return strings.Compare(a.UploadID, b.UploadID)
	})
	named := make([]string, 0, min(len(encrypted), manifest.MaxNamedSkipped))
	for _, m := range encrypted[:cap(named)] {
		named = append(named, "upload "+m.UploadID)
	}
	const order = "in the order named (the furthest down the chain first, so none builds on one before it)"
	how := "them " + order
	list := strings.Join(named, ", ")
	if n := len(encrypted) - len(named); n > 0 {
		list += fmt.Sprintf(", and %d more", n)
		how = "them. Delete those named first, " + order + ". Then delete the rest, which `cargoship dataset versions " +
			shellArg(where) + " --dataset-id " + shellArg(dataset) + "` marks encrypted, the same way: the highest version first, the " +
			"furthest down the chain"
	}
	return fmt.Sprintf(modeMixWarningPrefix+"this full version has a plaintext manifest, but the dataset it continues "+
		"still holds %d version(s) with an encrypted manifest (%s), so `dataset prune` refuses the dataset until you "+
		"`cargoship delete` %s\n", len(encrypted), list, how)
}

// uploadFullVersionHow is how an `upload --incremental` notice says to write a
// full version of the dataset (#1845 review). A plain upload sets no dataset,
// so it starts one of its own; `sync --force` of the same directory to the
// same destination continues the dataset of the directory's newest version
// there.
const uploadFullVersionHow = " (sync --force of this directory to this destination; " +
	"an upload without --incremental starts a dataset of its own)"

// incrementalModeMixNotice is the warning upload prints when flag, which chooses
// the transfer mode outright, stores an incremental the other way from the
// dataset's versions, whose mode is parentMode (#1845 review):
// --direct-upload=false or --direct-upload-threshold-mb 0 on a direct
// dataset, or --direct-upload or --force-direct-upload on a chunked one. The
// dataset then mixes the two, so prune can compact no version with the other
// mode's before it: it prunes only to the dataset's full version, or to a new
// one, which how says how to write.
func incrementalModeMixNotice(flag, parentMode, how string) string {
	this, theirs := "packs every file into chunks", "store each file as its own object"
	if parentMode == resume.TransferModeChunked {
		this, theirs = "stores each file as its own object", "are packed into chunks"
	}
	return fmt.Sprintf(modeMixWarningPrefix+"%s %s, but this dataset's versions %s, so from this version it mixes "+
		"the two, and `dataset prune` can't compact a version with the other mode's before it. Prune with a --keep-last that "+
		"keeps the dataset's full version, or write a full version%s and prune to it\n", flag, this, theirs, how)
}

// chunkFlagsFleetNotice is chunkFlagsNotice for ghostship run, printed before
// any cycle, so before it knows how each dataset stores its files. An
// incremental of a dataset whose versions are direct objects keeps that
// (#1798 review round 1), and its cycle logs that the flags apply later.
func chunkFlagsFleetNotice(flags []string) string {
	return strings.TrimSuffix(chunkFlagsNotice(flags), "\n") +
		". A dataset whose versions are direct objects keeps that until its next full version\n"
}

// chunkFlagsSet returns the chunkShapingFlags set on cmd's command line, as
// --name. --compression-level 0 is the default, content-aware selection per
// chunk, so it asks for nothing and is left out (#1798 review round 1).
func chunkFlagsSet(cmd *cobra.Command) []string {
	var set []string
	for _, f := range changedFlags(cmd, chunkShapingFlags...) {
		if f == "--compression-level" {
			if level, err := cmd.Flags().GetInt("compression-level"); err == nil && level == 0 {
				continue
			}
		}
		set = append(set, f)
	}
	return set
}

// shapesVerb is "shapes" or "shape", to agree with a list of flags.
func shapesVerb(flags []string) string {
	if len(flags) == 1 {
		return "shapes"
	}
	return "shape"
}

// validateTracingFlags checks upload's --tracing-exporter, and that the otlp
// exporter, when tracing is on, has the --tracing-endpoint it needs (#1463).
// Both were found by the tracer's setup, after the bucket was reached, and
// exited 1.
func validateTracingFlags(enabled bool, exporter, endpoint string) error {
	switch exporter {
	case "stdout", "otlp", "none":
	default:
		return fmt.Errorf("%w: invalid --tracing-exporter %q (must be stdout, otlp or none)", ErrUsage, exporter)
	}
	if enabled && exporter == "otlp" && endpoint == "" {
		return fmt.Errorf("%w: --tracing-exporter otlp needs --tracing-endpoint", ErrUsage)
	}
	return nil
}

// validateUploadNumbers checks upload's --direct-upload-workers and
// --tracing-sample-rate (#1651). Any value ran the upload: a negative worker
// count as the default, 256, and a rate outside 0.0-1.0 as the nearer end.
func validateUploadNumbers(cmd *cobra.Command) error {
	if w, _ := cmd.Flags().GetInt("direct-upload-workers"); w < 0 {
		return fmt.Errorf("%w: --direct-upload-workers must be 0 (the default, 256) or more, got %d", ErrUsage, w)
	}
	if r, _ := cmd.Flags().GetFloat64("tracing-sample-rate"); !(r >= 0 && r <= 1) { // and NaN
		return fmt.Errorf("%w: --tracing-sample-rate must be between 0.0 and 1.0, got %v", ErrUsage, r)
	}
	return nil
}

// validateTierDays checks --auto-tier's --tier-hot-days, --tier-cold-days and
// --tier-archive-days (#1651). A negative count put every file in that class
// or a colder one. Their order isn't checked: equal or swapped thresholds
// leave a class out, which a tiering policy can want.
func validateTierDays(cmd *cobra.Command) error {
	for _, name := range []string{"tier-hot-days", "tier-cold-days", "tier-archive-days"} {
		if d, _ := cmd.Flags().GetInt(name); d < 0 {
			return fmt.Errorf("%w: --%s must be 0 or more, got %d", ErrUsage, name, d)
		}
	}
	return nil
}

// validateCreateUploadNumbers checks create upload's --max-idle-conns and
// --idle-conn-timeout (#1651). --max-idle-conns sets the per-host limits on
// connections and on idle ones, where 0 is Go's: no limit on connections, and
// 2 idle. A negative count kept no connection for reuse, and a negative
// timeout meant no limit, as 0 does.
func validateCreateUploadNumbers(cmd *cobra.Command) error {
	if n, _ := cmd.Flags().GetInt("max-idle-conns"); n < 0 {
		return fmt.Errorf("%w: --max-idle-conns must be 0 (no limit on connections per host) or more, got %d", ErrUsage, n)
	}
	if d, _ := cmd.Flags().GetDuration("idle-conn-timeout"); d < 0 {
		return fmt.Errorf("%w: --idle-conn-timeout must be 0 (no limit) or more, got %s", ErrUsage, d)
	}
	return nil
}

// validateStorageClassFlag returns the class a --storage-class value names, in
// S3's spelling, or a usage error for a class CargoShip doesn't store in
// (#1463). It is case-insensitive and takes "-" for "_", as the cost commands
// do. upload, sync, create upload and migrate passed the value to S3 as given,
// so a typo was found by PutObject, after three retries, and the budget gate
// had already priced it at the STANDARD rate.
func validateStorageClassFlag(class string) (string, error) {
	c := cargoconfig.NormalizeStorageClass(class)
	if !cargoconfig.IsValidStorageClass(c) {
		return "", fmt.Errorf("%w: invalid --storage-class %q (must be STANDARD, STANDARD_IA, ONEZONE_IA, "+
			"INTELLIGENT_TIERING, GLACIER, GLACIER_IR or DEEP_ARCHIVE)", ErrUsage, class)
	}
	return string(c), nil
}
