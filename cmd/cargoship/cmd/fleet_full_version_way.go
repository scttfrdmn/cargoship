package cmd

import (
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// composeExec is what runs a command in the container the compose.yaml
// `ghostship init` writes runs the agent in.
const composeExec = "docker compose exec ghostship"

// fleetForceSync is the way to a new full version for an agent cycle that
// read S3 and refused what it found (#1784): the `cargoship sync --force`
// that backs up the cycle's source as the cycle does, with its excludes and
// its encryption. A bare `cargoship sync --force` scans with no excludes, so
// its full version backed up what the watch path's exclude_patterns keep
// out, and it stored that version without the watch path's encryption. The
// command runs where the agent runs, so the paths, the credentials and the
// budget store are the agent's. purpose says what the version is for.
//
// #2046: an agent on Windows runs without compose, so its command is the
// bare one, quoted for PowerShell, and said to be.
func fleetForceSync(p syncRunParams, purpose string) string {
	if runtime.GOOS == "windows" {
		return fmt.Sprintf("run `%s` once, in PowerShell, %s. Unlike a bare `cargoship sync --force`, %s",
			fleetForceSyncCommand(p), purpose, fleetForceSyncKeeps(p))
	}
	return fmt.Sprintf("run `%s %s` once, from the directory that holds the compose.yaml `ghostship init` wrote, "+
		"%s (on a host that runs the agent without compose, run it without `%s`). Unlike a bare `cargoship sync "+
		"--force`, %s", composeExec, fleetForceSyncCommand(p), purpose, composeExec, fleetForceSyncKeeps(p))
}

// fleetForceSyncKeeps says what the command fleetForceSync names keeps that
// a bare `cargoship sync --force` doesn't: the source's excludes, and its
// encryption. #2513 review 2, R1: an agent with no s3_config.kms_key_id and
// no encrypt_manifest has none to keep, and its command passes neither
// --kms-key-id nor --encrypt-manifest, so it stores a plaintext manifest and
// its data under the bucket's default encryption, which in a dataset whose
// versions are encrypted is outside the dataset's key. The refusal said it
// kept the encryption, beside a key refusal's warning of just that.
//
// The #2513 review, round 3, N1: an agent with a key and no encrypt_manifest
// keeps its source's encryption, its data under the key, but its command
// passes no --encrypt-manifest either, so over a dataset whose manifests are
// encrypted (encrypt_manifest turned off without drop_encryption) it stores
// a plaintext one, the file names in the clear. A refusal that comes before
// refuseFleetEncryptionDowngrade's said only that it kept the encryption.
func fleetForceSyncKeeps(p syncRunParams) string {
	if p.enc.kmsKeyID != "" && !p.enc.encryptManifest {
		why, set := "the config sets no `encrypt_manifest: true`", "set `encrypt_manifest: true` in the config first"
		if p.guardFlagOptIns { // #1632: flag mode
			why, set = "ghostship run was started without --encrypt-manifest",
				"start ghostship run with --encrypt-manifest first"
		}
		return "it keeps this source's excludes and encryption. It passes no --encrypt-manifest, as " + why + ", so it " +
			"stores a plaintext manifest, the dataset's file names in the clear, though its data is under the source's " +
			"key. Where the dataset's manifests are encrypted, " + set
	}
	if p.enc.kmsKeyID != "" || p.enc.encryptManifest {
		return "it keeps this source's excludes and encryption"
	}
	why, set := "the config sets no s3_config.kms_key_id",
		"set s3_config.kms_key_id and `encrypt_manifest: true` in the config first"
	if p.guardFlagOptIns { // #1632: flag mode
		why, set = "ghostship run was started without --kms-key-id",
			"start ghostship run with --kms-key-id and --encrypt-manifest first"
	}
	return "it keeps this source's excludes. It passes no key, as " + why + ", so it stores a plaintext manifest, " +
		"the dataset's file names in the clear, and its data under the bucket's default encryption, outside any key " +
		"of the dataset's. To store it encrypted, " + set
}

// fleetForceSyncCommand is the `cargoship sync --force` command line for
// p's source and destination, with what the cycle stores it with: its
// writer, its exclude patterns, its encryption, region and storage class,
// the chunk-shaping flags ghostship run was started with, its chunk tagging
// and delete tracking, its deletion guard and its budget project. Each value
// is quoted for the agent's shell (#2046, shellarg.Quote): POSIX, as in the
// compose container, or PowerShell on Windows. --ignore-budget is left out:
// without it the sync is held to the writer's cap, which fails safe.
func fleetForceSyncCommand(p syncRunParams) string {
	src := p.sourcePath
	if p.sourceLink != "" {
		// #1359: the watch path as configured, a link the cycle followed;
		// sync follows it too, and records it as the cycle does.
		src = p.sourceLink
	}
	url, writer := fleetSyncURL(p)
	args := []string{"cargoship", "sync", "--force", shellarg.Quote(src), shellarg.Quote(url)}
	if writer {
		args = append(args, "--writer-id", shellarg.Quote(p.writerID))
	}
	for _, pat := range p.excludePatterns {
		if pat != "" {
			args = append(args, "--exclude", shellarg.Quote(pat))
		}
	}
	if p.enc.kmsKeyID != "" {
		args = append(args, "--kms-key-id", shellarg.Quote(p.enc.kmsKeyID))
	}
	if p.enc.encryptManifest {
		args = append(args, "--encrypt-manifest")
	}
	if p.region != "" {
		args = append(args, "--region", shellarg.Quote(p.region))
	}
	if p.storageClass != "" {
		args = append(args, "--storage-class", shellarg.Quote(p.storageClass))
	}
	// #1828 review: --compression-level, --shard-count and --shard-strategy,
	// each as the cycle uses it, when ghostship run was started with it
	// (p.chunkFlags, #1647). Unset, ghostship run's defaults are sync's. Set,
	// one packs the version into chunks, as it packs every cycle, so passing
	// only those keeps the transfer mode the cycle's own choice would make.
	for _, f := range p.chunkFlags {
		switch f {
		case "--compression-level":
			args = append(args, f, strconv.Itoa(p.compressionLevel))
		case "--shard-count":
			args = append(args, f, strconv.Itoa(p.shardCount))
		case "--shard-strategy":
			args = append(args, f, shellarg.Quote(p.shardStrategy))
		}
	}
	if p.tagChunks {
		args = append(args, "--tag-chunks")
	}
	if p.trackDeletes {
		args = append(args, "--track-deletes")
	}
	if p.allowEmptySource {
		args = append(args, "--allow-empty-source")
	}
	if p.maxDeletePercent != 0 && p.maxDeletePercent != manifest.DefaultMaxDeletePercent {
		args = append(args, "--max-delete-percent", strconv.Itoa(p.maxDeletePercent))
	}
	if p.projectID != "" {
		args = append(args, "--project", shellarg.Quote(p.projectID))
	}
	return strings.Join(args, " ")
}

// fleetSyncURL is the S3 URL `cargoship sync --writer-id` writes to p's
// prefix from: the fleet base the writer's prefix is under, and true. A
// prefix that isn't a writer's under a base gives the prefix itself, and
// false: sync then writes there with no --writer-id.
func fleetSyncURL(p syncRunParams) (string, bool) {
	if p.writerID != "" {
		seg := pipeline.WriterPrefix("", p.writerID)
		if p.prefix == seg {
			return "s3://" + p.bucket, true
		}
		if base, ok := strings.CutSuffix(p.prefix, "/"+seg); ok && pipeline.WriterPrefix(base, p.writerID) == p.prefix {
			return "s3://" + p.bucket + "/" + base, true
		}
	}
	return "s3://" + p.bucket + "/" + p.prefix, false
}

// fleetDataLost is err, from the check of the version an agent cycle that
// read S3 builds on (syncParent.checkData, #1638), with the way to a full
// version that refusal names made the cycle's (#1828 review): fleetForceSync,
// as the cycle's other refusals name it (#1784). It named a bare `cargoship
// sync --force`, which backed up what the watch path's exclude_patterns keep
// out. Any other err is returned as it is.
func fleetDataLost(p syncRunParams, err error) error {
	var lost *parentDataLostError
	if errors.As(err, &lost) {
		lost.fleetWay = fleetForceSync(p, "to upload every file as a full version of the dataset")
	}
	return err
}

// removeCacheEntry is the way to a new full version for an agent cycle that
// diffs against its manifest cache (#1784): remove the entry. The writer
// can't read its manifests, so its cycles stay on the entry, and a
// `cargoship sync --force` doesn't end the refusals. With the entry gone the
// next cycle has no record of the dataset, so it uploads every file as a
// full version of a new dataset, as the watch path is configured. In the
// container the compose.yaml `ghostship init` writes runs, the entry is in
// the cargoship-state volume, so it is removed through `docker compose exec`.
func removeCacheEntry(p syncRunParams) string {
	return removeCacheEntryFor(p, "end the refusals")
}

// removeCacheEntryFor is removeCacheEntry, saying that a `cargoship sync
// --force` doesn't do what: end a refusal, or make the cycles build on a full
// version (#1854). A cycle with no manifest cache has no entry to remove: it
// reads its manifests from S3, so its way is fleetForceSync, as
// fleetChunkFlagsWay names for one (#2044 review). No caller reaches this
// with no cache, but one that did would panic the cycle.
func removeCacheEntryFor(p syncRunParams, what string) string {
	if p.manifestCache == nil {
		return fleetForceSync(p, "for a full version of the dataset")
	}
	rm := shellarg.RemoveCommand(agentPath(p.manifestCache.EntryPath(cacheKeyFor(p))))
	how := fmt.Sprintf("with `%s %s` from the directory that holds the compose.yaml `ghostship init` wrote, or with "+
		"`%s` on a host that runs the agent without compose", composeExec, rm, rm)
	if runtime.GOOS == "windows" {
		how = fmt.Sprintf("with `%s` in PowerShell", rm) // #2046: no compose on Windows
	}
	return fmt.Sprintf("remove this source's manifest cache entry, %s. The next cycle then uploads every file as a "+
		"full version of a new dataset, with the watch path's exclude_patterns and encryption. A `cargoship sync "+
		"--force` doesn't %s: this writer can't read its manifests, so its cycles stay on the entry", how, what)
}

// fleetChunkFlagsWay is how an agent cycle's note that its chunk-only flags
// wait for its dataset's next full version (chunkFlagsDeferredNotice) says
// to write one (#1854). It named no command. For a cycle that read S3 it is
// fleetForceSync, whose `cargoship sync --force` takes those flags, so its
// full version packs into chunks, in the dataset. For a cycle on its
// manifest cache it is removing the entry, since that writer's cycles don't
// build on a `cargoship sync --force` (#1784). It is "" for a cycle on
// neither, which writes a full version itself.
func fleetChunkFlagsWay(p syncRunParams, deltaSource string) string {
	switch {
	case deltaSource == deltaSourceS3:
		return "; " + fleetForceSync(p, "to write it now")
	case deltaSource == deltaSourceCache && p.manifestCache != nil:
		return "; to write it, " + removeCacheEntryFor(p, "make this writer's cycles build on one")
	}
	return ""
}

// agentPath is path as absolute, since the commands that name it run from
// another directory. One rooted with "/" is kept as it is: it is the
// agent's own path, and a container's on a Windows host, where
// filepath.Abs would give it the host's drive (as LastScanReset does).
func agentPath(path string) string {
	if filepath.IsAbs(path) || strings.HasPrefix(path, "/") {
		return path
	}
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return path
}

// validateExcludes refuses a `sync --exclude` pattern that isn't a valid
// filepath.Match pattern, as a signed config's exclude_patterns are refused
// (#1784). It would match nothing, so the paths it names would be backed up.
func validateExcludes(patterns []string) error {
	for _, pat := range patterns {
		if _, err := filepath.Match(filepath.ToSlash(pat), ""); err != nil {
			return fmt.Errorf("%w: --exclude %q is not a valid pattern: %w", ErrUsage, pat, err)
		}
	}
	return nil
}
