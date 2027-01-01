package manifest

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/internal/sourcefs"
	"github.com/scttfrdmn/cargoship/pkg/encryption"
)

// SyncType constants for manifest sync types (Issue #148)
const (
	SyncTypeFull        = "full"
	SyncTypeIncremental = "incremental"
)

// FileInfo represents local filesystem file information for sync comparison
type FileInfo struct {
	Path    string
	Size    int64
	ModTime time.Time
	IsDir   bool
}

// DeltaResult represents the result of comparing local files against a manifest
type DeltaResult struct {
	New      []FileInfo // Files that don't exist in previous manifest
	Modified []FileInfo // Files that changed (size or mtime)
	Deleted  []string   // Files in manifest but not in local filesystem
	Same     []FileInfo // Files that haven't changed
	// NotRegular are the paths the scan now finds as a symbolic link or a
	// special file (SyncOptions.SkippedPaths) where the previous manifest
	// records a file, or under which it records files, as at a directory
	// that is now a link, sorted by path (#1864). One stands for all the
	// files at or under it. They are no change: a version records nothing
	// there, so the previous version's copies stand, as `upload
	// --incremental` keeps them (#1818). `sync --track-deletes` recorded them
	// deleted, so the dataset no longer restored them, while upload kept
	// them. A caller warns of each path once (NotRegularPath.Note).
	NotRegular []NotRegularPath
}

// SyncOptions configures delta detection behavior (Issue #148)
type SyncOptions struct {
	// UseChecksum enables SHA256 checksum comparison (slower but guaranteed accuracy)
	UseChecksum bool

	// TrackDeletes includes deleted files in delta result
	TrackDeletes bool

	// IgnorePatterns excludes paths from the delta, using the same matching as the
	// uploader's exclude_patterns (MatchesExcludePattern): a bare pattern matches any
	// path segment, so it excludes a directory and its whole subtree.
	//
	// Prefer ScanLocalFilesExcluding, which also prunes the walk instead of scanning
	// and then discarding. This field exists for callers that supply their own file
	// list. It was inert until #716.
	IgnorePatterns []string

	// SkippedPaths are the entries the scan skipped for not being regular
	// files, as LocalTree.SkippedPaths holds them (#1864). A previous file at
	// one of their paths, or under one, is reported in DeltaResult.NotRegular,
	// and never as deleted. nil, as from a caller with only a file list,
	// judges no path that way: such a file is deleted, as before.
	SkippedPaths map[string]fs.FileMode
}

// RelativeToSource returns entryPath relative to sourcePath when it sits under it,
// otherwise entryPath unchanged. Manifests store FileEntry.Path as the full
// (source-prefixed) walked path; readers that compare against source-relative paths
// normalize through this, or, with the version's files to judge its OS by, through
// SourceRelative, as incremental delta detection (ComputeDelta) and restore layout
// do (#1943). Comparison is in slash form and requires a path-segment boundary so
// "/a/bc" is not treated as under "/a/b" (Issue #624).
//
// #1782: a path that isn't under the root as recorded is compared again with
// both cleaned. The walk joins each name to the root, which cleans it, so a root
// recorded relative or unclean holds its files under its cleaned form: a
// ghostship cycle of "./src" recorded "./src" with "src/a.txt", and one of
// "/srv/./data" recorded it with "/srv/data/a.txt". Neither matched, so the next
// cycle's delta saw every file as new, and restore wrote each under its whole
// path. A path that was under the root as recorded relates exactly as before.
//
// #1826: under an absolute or drive-relative Windows root (`C:\Data`,
// "C:foo", `\\srv\share`), a path that is under neither is compared once
// more, cleaned, with the root's case folded: `c:\data\x` is x. NTFS and SMB
// compare names without case, and GetFullPathName keeps the case the user
// typed, so a chain whose versions spell the root two ways holds the newer
// spelling's root with the older one's paths once it is merged. A POSIX root
// keeps its case. A reader that knows a version is a Windows writer's by its
// files, as restore does (pathReading.folds), folds a relative root too.
func RelativeToSource(sourcePath, entryPath string) string {
	return relativeTo(sourcePath, entryPath, windowsSourcePath(sourcePath) || hasDrive(sourcePath))
}

// relativeTo is RelativeToSource, the root's case folded last when fold
// says the root has no case (#1826).
func relativeTo(sourcePath, entryPath string, fold bool) string {
	if sourcePath == "" {
		return entryPath
	}
	e := filepath.ToSlash(entryPath)
	s := filepath.ToSlash(sourcePath)
	// As recorded first, so a path that was under the root relates exactly as
	// it did; then both cleaned; then, for a root without case, cleaned and
	// folded.
	if rel, ok := underSourceRoot(strings.TrimRight(s, "/"), e, false); ok {
		return rel
	}
	r, c := strings.TrimRight(path.Clean(s), "/"), path.Clean(e)
	if rel, ok := underSourceRoot(r, c, false); ok {
		return rel
	}
	if !fold {
		return entryPath
	}
	if rel, ok := underSourceRoot(r, c, true); ok {
		return rel
	}
	return entryPath
}

// underSourceRoot returns e relative to r, both in slash form, when e is r or
// under it at a segment boundary, r compared without case when fold says so.
// e that is r is its base name.
func underSourceRoot(r, e string, fold bool) (string, bool) {
	same := func(a, b string) bool { return a == b || fold && sameButCase(a, b) }
	if same(e, r) {
		return path.Base(e), true
	}
	if n := len(r); len(e) > n && e[n] == '/' && same(e[:n], r) {
		return e[n+1:], true
	}
	return "", false
}

// ComputeDelta compares local filesystem state against a previous manifest (Issue #148)
// Returns files that are new, modified, deleted, or unchanged
func ComputeDelta(localFiles []FileInfo, previousManifest *Manifest, opts *SyncOptions) (*DeltaResult, error) {
	if opts == nil {
		opts = &SyncOptions{}
	}

	result := &DeltaResult{
		New:      make([]FileInfo, 0),
		Modified: make([]FileInfo, 0),
		Deleted:  make([]string, 0),
		Same:     make([]FileInfo, 0),
	}

	// Build index of previous manifest files for O(1) lookups, keyed by the
	// source-relative path so it matches ScanLocalFiles output; FileEntry.Path
	// is stored as the full (source-prefixed) walked path (#624). #1943: as a
	// restore of it places them (PlacedFiles), in slash form, as deltaKey
	// gives them. Of two spellings of one file, the newer wins, and the
	// other's path is shadowed.
	manifestFiles := make(map[string]FileEntry)
	var shadowed []string
	if previousManifest != nil {
		manifestFiles, shadowed = placeFiles(previousManifest)
	}

	// Compare local files against manifest
	for _, localFile := range localFiles {
		// #716: honour IgnorePatterns, which was declared and never read. Callers that
		// scan the tree themselves (the library examples do) had no way to express
		// exclusions, and a field that looks functional but is not is how
		// exclude_patterns (#711), --checksum (#678) and FileChecksums (#725) each went
		// wrong. ScanLocalFilesExcluding already filters, so for the CLI paths this is a
		// no-op second pass; it exists so the option means something for every caller.
		if MatchesExcludePattern(localFile.Path, opts.IgnorePatterns) {
			continue
		}
		// Skip directories
		if localFile.IsDir {
			continue
		}

		key := deltaKey(localFile.Path)
		manifestFile, existsInManifest := manifestFiles[key]

		if !existsInManifest {
			// New file - doesn't exist in previous manifest
			result.New = append(result.New, localFile)
		} else {
			// File exists in manifest - check if changed. An entry with no S3Key
			// was never stored (#902: a failed run used to write its manifest
			// anyway), so it must be uploaded again however unchanged it looks.
			if manifestFile.S3Key == "" || hasChanged(localFile, manifestFile, opts) {
				result.Modified = append(result.Modified, localFile)
			} else {
				result.Same = append(result.Same, localFile)
			}

			// Mark as seen
			delete(manifestFiles, key)
		}
	}

	// #1864: a previous file whose path is now a link or a special file isn't
	// stored, and its copy stands, as upload keeps it (#1818), so it is no
	// deletion. Nor is one under such a path, as under a directory that is
	// now a link or a Windows junction, which the scan doesn't walk into. With
	// delete tracking or without, each path is reported once, so a caller
	// warns of it.
	if len(opts.SkippedPaths) > 0 {
		kept := make(map[string]*NotRegularPath)
		for key, file := range manifestFiles {
			at, mode, ok := skippedAtOrAbove(opts.SkippedPaths, key)
			if !ok {
				continue
			}
			p := kept[at]
			if p == nil {
				p = &NotRegularPath{At: at, Type: mode}
				kept[at] = p
			}
			p.Dir = p.Dir || at != key
			p.Files++
			switch {
			case file.unordered:
				p.Unordered++ // two copies stand (#1982)
			case file.S3Key == "":
				p.Unstored++
			}
			delete(manifestFiles, key)
		}
		for _, p := range kept {
			result.NotRegular = append(result.NotRegular, *p)
		}
		sort.Slice(result.NotRegular, func(i, j int) bool { return result.NotRegular[i].At < result.NotRegular[j].At })
	}

	// Track deleted files if requested
	if opts.TrackDeletes {
		// Emit the stored (full) FileEntry.Path so tombstones match the manifest
		// chain (#555), even though the lookup map is keyed by the relative path.
		for _, file := range manifestFiles {
			result.Deleted = append(result.Deleted, file.Path)
		}
		// #1943 review round 2: and each other spelling of a file the
		// dataset holds, which no scan finds, as before #1943, so the newer
		// version records one. Round 3: only when its place no longer holds
		// a file in the source, as its spelling's is recorded. MergeChain
		// gives an older version's paths the newest root's spelling (#1826)
		// and keys the newest version's tombstones as written, so a
		// tombstone of a shadowed spelling can name the live file's entry
		// and take it out of the dataset. A place the scan found, or one
		// under a link or a special file (#1864), is no longer in the index.
		if len(shadowed) > 0 {
			place := SourceRelative(previousManifest)
			for _, p := range shadowed {
				rel, _ := place(p)
				if _, gone := manifestFiles[rel]; !gone {
					continue // the place still holds a file
				}
				result.Deleted = append(result.Deleted, p)
			}
		}
	}

	return result, nil
}

// deltaKey is the form ComputeDelta matches a path in: slash-separated. The
// previous manifest's side comes from SourceRelative, in slash form; the local
// scan's from filepath.Rel, in OS separators. Matching them raw made every file
// below the top level New on every Windows sync (a full re-upload) and, with
// --track-deletes, Deleted too (#1004). The delta still reports the OS form,
// which is what the pipeline's include filter compares against.
func deltaKey(p string) string {
	return filepath.ToSlash(p)
}

// skippedAtOrAbove finds key, a previous file's delta key, or the nearest
// directory above it in skipped, and returns that path and its type bits
// (#1864).
func skippedAtOrAbove(skipped map[string]fs.FileMode, key string) (string, fs.FileMode, bool) {
	for p := key; p != "." && p != "/" && p != ""; p = path.Dir(p) {
		if mode, ok := skipped[p]; ok {
			return p, mode, true
		}
	}
	return "", 0, false
}

// hasChanged determines if a local file has changed compared to manifest entry
func hasChanged(local FileInfo, manifest FileEntry, opts *SyncOptions) bool {
	// Size change always indicates modification
	if local.Size != manifest.Size {
		return true
	}

	// #918: any modification-time difference is a change, not only a newer one.
	// After() missed a file replaced by a same-size OLDER copy (cp -p, rsync -t
	// of an earlier version, a snapshot restore), so its current content was
	// never backed up. Both times come from the same filesystem's stat, so clock
	// skew doesn't enter into it.
	if !sameModTime(local.ModTime, manifest.ModTime) {
		return true
	}

	// TODO: Implement checksum comparison when opts.UseChecksum is true
	// This would require computing SHA256 of local file and comparing
	// to manifest.Checksum (when available)

	return false
}

// sameModTime reports whether a local modification time matches a recorded one.
// Besides exact equality, it accepts the recorded time truncated to a coarser
// filesystem's precision (NTFS's 100 ns, 1µs, exFAT's 10 ms, 1s, or FAT's 2s).
// Restoring onto such a filesystem rounds the time down, and that must not make
// every restored file look changed. An older copy almost never lands exactly on
// that truncation.
//
// #1004: 100 ns was missing, so a tree recorded with nanosecond times on Linux or
// macOS and restored onto NTFS read as changed in every file and was re-uploaded
// in full by the next sync. #1454: the same for exFAT's 10 ms. #1643: and for
// 1 ms, the precision of a copy through Java's File.setLastModified and some
// FUSE mounts, and for FAT's 2 s rounded up, as Windows may round it.
func sameModTime(local, recorded time.Time) bool {
	if local.Equal(recorded) {
		return true
	}
	for _, d := range []time.Duration{ntfsTimePrecision, time.Microsecond, time.Millisecond, exfatTimePrecision, time.Second, fatTimePrecision} {
		if local.Equal(recorded.Truncate(d)) {
			return true
		}
	}
	// FAT's round-up, only for a time recorded finer than a second (#1643
	// review). On a whole-second filesystem (HFS+, ext4 with 128-byte inodes,
	// sshfs) a time recorded as 10:30:15 rounds up to 10:30:16, and that is
	// also what a same-size rewrite in the next second reads, so it counted as
	// unchanged and was never uploaded. A whole odd second copied to FAT reads
	// as changed once instead.
	return recorded.Nanosecond() != 0 && local.Equal(recorded.Truncate(fatTimePrecision).Add(fatTimePrecision))
}

// ScanLocalFiles scans a directory and returns file information for sync comparison (Issue #148).
//
// Equivalent to ScanLocalFilesExcluding with no patterns.
func ScanLocalFiles(rootPath string) ([]FileInfo, error) {
	return ScanLocalFilesExcluding(rootPath, nil)
}

// ScanLocalFilesExcluding scans a directory for sync comparison, omitting anything
// excludePatterns matches (#716).
//
// The delta MUST apply the same exclusions as the uploader. When it did not, every
// excluded file was reported New on every cycle — it is never stored, so it is never
// in the previous manifest, so it is New again next time. HasChanges() was therefore
// true forever, the no-changes path was never reached, and each cycle uploaded nothing
// while still writing a new (empty) manifest version. On the deployment that exposed
// this, 12,622 excluded files produced one empty dataset version every 6 hours, and the
// chain grew without bound.
//
// This is the same defect #693 fixed for non-regular files, in the same function, for
// the same reason: anything the delta reports but the pipeline will not store makes the
// delta unable to converge. Keep the two rule sets together.
//
// Excluded DIRECTORIES are pruned with filepath.SkipDir rather than filtered per entry,
// so an excluded subtree is never walked — on that deployment it skips a 20 GB,
// 12,237-file recycle bin per cycle instead of stat-ing all of it to discard it.
func ScanLocalFilesExcluding(rootPath string, excludePatterns []string) ([]FileInfo, error) {
	tree, err := ScanLocalTree(rootPath, excludePatterns)
	if err != nil {
		return nil, err
	}
	return tree.Files, nil
}

// ScanLocalTree is ScanLocalFilesExcluding that also reports what the scan
// skipped: the symbolic links, which are never followed, and the FIFOs, sockets
// and device nodes (#1239). A caller warns about them, and refuses a tree that
// holds nothing else (LocalTree.NothingToUpload). It reports, too, the
// temporary files of a stopped restore it left out (#2660), which a caller
// names.
//
// It is ScanLocalTreeAt of rootPath's absolute path, opened for the scan.
func ScanLocalTree(rootPath string, excludePatterns []string) (*LocalTree, error) {
	absRoot, err := filepath.Abs(rootPath)
	if err != nil {
		return nil, fmt.Errorf("failed to get absolute path: %w", err)
	}
	root := sourcefs.Open(absRoot)
	defer func() { _ = root.Close() }()
	return ScanLocalTreeAt(root, excludePatterns)
}

// ScanLocalTreeAt is ScanLocalTree of root, read through its handle
// (#2273): every name below it is read relative to the directory root holds,
// following no link, so a directory on root's path, or root itself, swapped
// for a link since root was opened changes nothing the scan reads. A
// ghostship cycle opens its watch path once and scans it so. The paths the
// tree and its errors name are below root's absolute path.
func ScanLocalTreeAt(root *sourcefs.Root, excludePatterns []string) (*LocalTree, error) {
	tree := &LocalTree{}

	// Get absolute path for consistent comparisons
	walkRoot := root.Path()
	absRoot, err := filepath.Abs(walkRoot)
	if err != nil {
		return nil, fmt.Errorf("failed to get absolute path: %w", err)
	}
	tree.Root = absRoot

	// #705: paths the walk could not read. Collected rather than returned immediately so
	// the error names the full extent of the problem instead of whichever path happened
	// to fail first.
	var unreadable []string

	// #1003: files whose names are not valid UTF-8, relative to absRoot. A root that
	// is not valid UTF-8 would corrupt every name the same way, so it fails up front.
	var nonUTF8 []string
	if !StorablePathName(absRoot) {
		return nil, &NonUTF8PathsError{Root: absRoot}
	}

	err = root.Walk(func(walked string, info os.FileInfo, err error) error {
		// Below absRoot, as a walk of it names it: root may have been
		// opened at a relative path.
		relPath, relErr := filepath.Rel(walkRoot, walked)
		if relErr != nil {
			return fmt.Errorf("failed to get relative path: %w", relErr)
		}
		path := filepath.Join(absRoot, relPath)
		if err != nil {
			// #705: this used to `return nil` under a comment claiming it logged. It did
			// not log, and it did not stop: an unreadable SOURCE ROOT produced zero files,
			// an empty delta, and a cheerful "no changes; nothing to back up" — an
			// unattended agent reporting success while backing up nothing at all.
			//
			// A root that cannot be walked is never a legitimate empty tree, so it fails
			// immediately and separately: the message needs to say "could not read your
			// source", not "N paths were skipped".
			if relPath == "." {
				return fmt.Errorf("cannot read source directory %s: %w", absRoot, err)
			}

			// A file that vanished mid-walk is NORMAL on a live filesystem — something was
			// deleted between readdir and lstat. Failing on that would make an unattended
			// agent flaky on exactly the churn it exists to capture, so it is skipped
			// silently. Everything else (permission denied, I/O error) means the source
			// contains data we cannot see, which must not be silently omitted from a
			// backup.
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}

			// An EXCLUDED path must not be reported, or the escape hatch this error
			// recommends ("exclude them deliberately") would not work. Checked here,
			// before recording, because the exclusion test further down is never reached
			// on the error path. Caught by the test for exactly that remedy.
			if MatchesExcludePattern(relPath, excludePatterns) {
				return filepath.SkipDir
			}

			unreadable = append(unreadable, path)
			// Cannot descend into an unreadable directory anyway, and reporting it once is
			// more useful than reporting every child it contains.
			if info != nil && info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		// The root itself. #1336: filepath.Walk doesn't follow a root that is a
		// symbolic link, and this returned nil for it as for a directory, so a
		// source that is a link to a directory saw no entries: sync reported
		// everything up to date and every ghostship cycle "no changes", while
		// nothing was stored. It is skipped as the links under it are, so
		// NothingToUpload refuses it, naming where it points (#1359). upload and
		// sync resolve such a root first (ResolveSourceRoot) and scan the
		// directory. A root that is a file can't be a source tree either.
		if relPath == "." {
			switch {
			case info.IsDir():
			case info.Mode()&os.ModeSymlink != 0:
				tree.skipRoot(path, info.Mode(), RootLinkTarget(path))
			default:
				return fmt.Errorf("source path %s is not a directory", absRoot)
			}
			return nil
		}

		// #716: apply the uploader's exclusions here too. Pruning the directory is
		// what makes this cheap; returning nil would still descend into it.
		if MatchesExcludePattern(relPath, excludePatterns) {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		// Emit ONLY regular files: exactly what the pipeline can archive (#693).
		//
		// filepath.Walk uses Lstat, so it hands over directories, symlinks, FIFOs, sockets
		// and device nodes. The pipeline skips symlinks in its scanner and rejects every
		// non-regular file at open time (ensureRegularFile). Emitting them here made them
		// permanently "New" in the delta: counted as work, never stored, never present in
		// the resulting manifest, and so New again next cycle. The delta could not
		// converge and every cycle produced an upload — on a 30s interval, thousands a day
		// with nothing changed.
		//
		// If FollowSymlinks ever becomes settable (it is declared but never set true), this
		// rule and the scanner's must move together, or they will drift apart again.
		//
		// #1239: each one is recorded, so the caller can name it. Dropping them without a
		// word made a tree of symlinks look empty.
		// Directories are walked into, not skipped: they hold the files. Recording
		// them made every sync warn about each subdirectory and failed a tree of
		// empty directories as "nothing to upload".
		if info.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			tree.skipUnder(path, relPath, info.Mode())
			return nil
		}
		// #2660: a temporary file a stopped restore left is left out, and
		// recorded, so the caller names it. The pipeline's scanner has the same
		// rule, or the delta would list it as new each run, and never store it.
		if IsRestoreTempName(filepath.Base(relPath)) {
			tree.RestoreTemps = append(tree.RestoreTemps, path)
			return nil
		}

		// #1003: a name that isn't valid UTF-8 can't be stored in a manifest, so the
		// pipeline refuses it too. Collected, like unreadable paths, so the error names
		// every one. Checked after the exclusions, which are the escape hatch.
		if !StorablePathName(relPath) {
			nonUTF8 = append(nonUTF8, relPath)
			return nil
		}

		tree.Files = append(tree.Files, FileInfo{
			Path:    relPath,
			Size:    info.Size(),
			ModTime: info.ModTime(),
			IsDir:   info.IsDir(),
		})

		return nil
	})

	if err != nil {
		return nil, fmt.Errorf("failed to scan directory: %w", err)
	}

	// #705: fail rather than return a partial tree. Silently omitting files the source
	// contains is the one outcome a backup must never produce: the cycle would report
	// success, the manifest would describe less than the source, and nothing downstream
	// could distinguish "not backed up" from "not present". Failing is loud, persists
	// until fixed, and uploads nothing in the meantime, so it cannot corrupt the dataset
	// or the version chain.
	if len(unreadable) > 0 {
		return nil, &UnreadablePathsError{Root: absRoot, Paths: unreadable}
	}
	if len(nonUTF8) > 0 {
		return nil, &NonUTF8PathsError{Root: absRoot, Paths: nonUTF8}
	}

	return tree, nil
}

// UnreadablePathsError reports source paths the scan could not read (#705).
//
// A distinct type because the remedy is specific and worth stating: the agent needs read
// access to the data, which on a container deployment usually means running as the uid
// that owns it rather than the image's default. Paths that merely vanished mid-walk are
// NOT reported here — that is normal churn on a live filesystem.
type UnreadablePathsError struct {
	Root  string
	Paths []string
}

func (e *UnreadablePathsError) Error() string {
	const show = 5
	shown := e.Paths
	suffix := ""
	if len(shown) > show {
		shown = shown[:show]
		suffix = fmt.Sprintf(" (and %d more)", len(e.Paths)-show)
	}
	return fmt.Sprintf("cannot read %d path(s) under %s: %s%s. "+
		"Refusing to back up a partial source: these files would be silently missing from the "+
		"backup with nothing to distinguish them from files that never existed. Grant the agent "+
		"read access (in a container, run as the uid that owns the data), or exclude them "+
		"deliberately via exclude_patterns",
		len(e.Paths), e.Root, strings.Join(shown, ", "), suffix)
}

// FindLatestManifestForSource finds the most recent manifest for a given source path from S3 (Issue #148)
// This searches through all manifests in the bucket/prefix and returns the most recent one
// that matches the source path. Returns nil if no matching manifest is found.
//
// #992: a manifest that is listed but can't be read is an error (see
// ListAllManifests), never "not found". It could be this source's newest version, so
// answering without it would make sync diff against an older one, or start over.
func FindLatestManifestForSource(ctx context.Context, s3Client *s3.Client, bucket, prefix, sourcePath string) (*Manifest, error) {
	return findLatestManifestForSource(ctx, s3Client, bucket, prefix, sourcePath, plaintextManifests)
}

// FindLatestManifestForSourceWithDecryption is FindLatestManifestForSource that
// also considers encrypted manifests (--encrypt-manifest), decrypting them with
// kmsClient (#990). Without it a sync whose versions are encrypted never finds
// its predecessor and uploads everything again as a new chain. An encrypted
// manifest that can't be decrypted, including when kmsClient is nil, is
// reported in the *UnreadableManifestsError like any other unreadable manifest.
func FindLatestManifestForSourceWithDecryption(ctx context.Context, s3Client *s3.Client, kmsClient encryption.KMSClient,
	bucket, prefix, sourcePath string) (*Manifest, error) {
	return findLatestManifestForSource(ctx, s3Client, bucket, prefix, sourcePath, decryptingManifests(kmsClient))
}

func findLatestManifestForSource(ctx context.Context, s3Client *s3.Client, bucket, prefix, sourcePath string, r manifestReader) (*Manifest, error) {
	root, err := DirectoryRoot(sourcePath)
	if err != nil {
		return nil, fmt.Errorf("failed to get absolute source path: %w", err)
	}
	v, err := findRootVersions(ctx, s3Client, bucket, prefix, root, r)
	if err != nil {
		return nil, err
	}
	return v.Latest, nil
}

// RootVersions is what is stored for a sync's SourceRoot (#1359).
type RootVersions struct {
	// Latest is the head of the root's resolved directory's newest dataset
	// (pickLatest, #1453): the version a sync of the root extends. nil when
	// there is none.
	Latest *Manifest
	// ViaGiven is the same pick among the manifests recorded under the root's
	// given path: as the link (source_link), or as the directory itself
	// (source_path, with no source_link). nil when there is none.
	ViaGiven *Manifest
}

// Retargeted reports whether the root's given path resolved to another
// directory the last time it was synced: a link that now points elsewhere,
// a path that was a link and now is a directory, or the other way round.
func (v RootVersions) Retargeted(root SourceRoot) bool {
	return v.ViaGiven != nil && !samePath(v.ViaGiven.SourcePath, root.Resolved)
}

// FindRootVersionsWithDecryption lists the manifests under bucket/prefix once
// and returns the RootVersions of root, as LatestForRoot picks them.
// Encrypted manifests are read too, with kmsClient (#990). Errors are as for
// FindLatestManifestForSourceWithDecryption.
func FindRootVersionsWithDecryption(ctx context.Context, s3Client *s3.Client, kmsClient encryption.KMSClient,
	bucket, prefix string, root SourceRoot) (RootVersions, error) {
	return findRootVersions(ctx, s3Client, bucket, prefix, root, decryptingManifests(kmsClient))
}

func findRootVersions(ctx context.Context, s3Client *s3.Client, bucket, prefix string, root SourceRoot, r manifestReader) (RootVersions, error) {
	manifests, _, err := listAllManifests(ctx, s3Client, bucket, prefix, r)
	if err != nil {
		return RootVersions{}, fmt.Errorf("failed to list manifests: %w", err)
	}
	return LatestForRoot(manifests, root), nil
}

// LatestForRoot picks root's RootVersions from manifests (#1359), each the
// version pickLatest picks among the manifests that match (#1453).
//
// A version belongs to root when its source_path is root's resolved
// directory. That is the match sync has always made: a manifest records the
// directory it read, and before v0.48.0 a source was always read as given, so
// every existing dataset still matches its directory, with or without
// source_link. A link that now points at another directory therefore
// continues that directory's dataset, or starts one, never the dataset of the
// directory it pointed at before; ViaGiven is how the caller tells the user.
func LatestForRoot(manifests []*Manifest, root SourceRoot) RootVersions {
	var resolved, viaGiven []*Manifest
	for _, m := range manifests {
		if samePath(m.SourcePath, root.Resolved) {
			resolved = append(resolved, m)
		}
		given := m.SourceLink
		if given == "" {
			given = m.SourcePath
		}
		if samePath(given, root.Given) {
			viaGiven = append(viaGiven, m)
		}
	}
	return RootVersions{Latest: pickLatest(resolved), ViaGiven: pickLatest(viaGiven)}
}

// pickLatest returns the version of ms a sync builds on: the head of the
// dataset written last (#1453). It returns nil when ms is empty.
//
// The dataset written last is the one with the newest CreatedAt among its
// versions. Its head is a version no other of ms names as its previous one;
// when the dataset forked, the highest-numbered head (the HEAD restore picks),
// then the newest. CreatedAt comes from the writer's clock, so it orders
// datasets but not the versions of one: taking the newest version outright
// built on the parent whenever the clock had stepped back since (an NTP
// correction, a Pi or NAS booting with a stale clock), which forked the
// dataset, repeated its version number and uploaded every change since the
// parent again.
func pickLatest(ms []*Manifest) *Manifest {
	if len(ms) == 0 {
		return nil
	}
	byID := make(map[string]*Manifest, len(ms))
	named := make(map[string]bool, len(ms))
	newest := ms[0]
	for _, m := range ms {
		byID[m.UploadID] = m
		if m.PreviousManifestID != "" {
			named[m.PreviousManifestID] = true
		}
		if m.CreatedAt.After(newest.CreatedAt) {
			newest = m
		}
	}
	dataset := datasetKeys(byID)
	want := dataset(newest)
	var best *Manifest
	for _, m := range ms {
		if named[m.UploadID] || dataset(m) != want {
			continue
		}
		if best == nil || m.VersionOrdinal > best.VersionOrdinal ||
			(m.VersionOrdinal == best.VersionOrdinal && m.CreatedAt.After(best.CreatedAt)) {
			best = m
		}
	}
	if best == nil {
		return newest // every version is named by another: a cycle, which sync never writes
	}
	return best
}

// datasetKeys returns a function naming the dataset of a version in byID as
// DatasetIDOf does, following previous-version links through byID only: the
// first recorded DatasetID, else the UploadID of the chain's first version. A
// chain that leaves byID ends at the last version it reaches.
func datasetKeys(byID map[string]*Manifest) func(*Manifest) string {
	memo := make(map[string]string, len(byID))
	return func(m *Manifest) string {
		var walked []string
		key := ""
		for cur := m; key == ""; {
			if k, ok := memo[cur.UploadID]; ok {
				key = k
				break
			}
			walked = append(walked, cur.UploadID)
			next := byID[cur.PreviousManifestID]
			switch {
			case cur.DatasetID != "":
				key = cur.DatasetID
			case cur.PreviousManifestID == "" || next == nil || len(walked) > len(byID):
				key = cur.UploadID
			default:
				cur = next
			}
		}
		for _, id := range walked {
			memo[id] = key
		}
		return key
	}
}

// samePath reports whether a and b are the same path once made absolute, the
// comparison sync has always made. A path that can't be made absolute
// matches nothing.
func samePath(a, b string) bool {
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	return errA == nil && errB == nil && absA == absB
}

// UnreadableManifest is a listed upload whose manifest exists but couldn't be read.
type UnreadableManifest struct {
	UploadID string
	Err      error
	// Dependents are the uploads, among the manifests that could be read,
	// whose chain runs through this one (DependentUploads): later versions
	// that don't restore without it (#1849 review). The furthest down the
	// chain first, then the latest created, then by ID (round 3): an order
	// `cargoship delete` takes them in, since none builds on one before it.
	Dependents []string
	// MaybeDependents are the uploads, among the manifests that could be
	// read, whose chain runs into another manifest that can't be read before
	// it ends, so whether it runs through this one is unknown (#1849 review
	// round 3). In Dependents' order, at most MaxNamedSkipped of them
	// (round 4): MaybeDependentCount is how many there are.
	MaybeDependents     []string
	MaybeDependentCount int
}

// UnreadableManifestsError reports manifests that ListAllManifests listed but
// couldn't read: a 403, a KMS denial, throttling, a corrupt object, or one over
// the size and count limits (#992, #1035). It unwraps to each underlying error.
type UnreadableManifestsError struct {
	Bucket     string
	ListPrefix string
	Manifests  []UnreadableManifest
}

// Error names the first five manifests, each with its error, and counts the
// rest. #3166 review round 7: of the rest, the ones the format floor
// refused as a release before v0.58.0 wrote them are counted with the way
// on from them (floor.UnnamedManifests), which the error of each named one
// gives.
func (e *UnreadableManifestsError) Error() string {
	const show = 5
	parts := make([]string, 0, show+1)
	for i, u := range e.Manifests {
		if i == show {
			parts = append(parts, fmt.Sprintf("and %d more", len(e.Manifests)-show)+
				floor.UnnamedManifests(belowFloor(e.Manifests[show:]), len(e.Manifests)-show))
			break
		}
		parts = append(parts, fmt.Sprintf("%s (%v)", u.UploadID, u.Err))
	}
	return fmt.Sprintf("%d manifest(s) under s3://%s/%s exist but could not be read: %s",
		len(e.Manifests), e.Bucket, e.ListPrefix, strings.Join(parts, "; "))
}

// belowFloor counts the manifests of ms the format floor refused as a
// release before v0.58.0 wrote them (floor.ErrBelow).
func belowFloor(ms []UnreadableManifest) int {
	n := 0
	for _, m := range ms {
		if errors.Is(m.Err, floor.ErrBelow) {
			n++
		}
	}
	return n
}

// Unwrap returns the underlying read errors, so errors.As sees an AccessDenied
// or a NoSuchKey inside.
func (e *UnreadableManifestsError) Unwrap() []error {
	errs := make([]error, 0, len(e.Manifests))
	for _, u := range e.Manifests {
		errs = append(errs, u.Err)
	}
	return errs
}

// ListAllManifests lists and parses every completed-upload manifest under
// s3://bucket/<prefix>/uploads/. Exported for the dashboard's completed-uploads
// inventory (#449); also used internally by FindLatestManifestForSource.
//
// A manifest that is listed but can't be read makes it return an
// *UnreadableManifestsError, along with the manifests it could read (#992). It
// used to skip them silently, so an unreadable newest version was simply missing:
// sync then diffed against an older version, or re-uploaded everything as a new
// chain. A manifest deleted between the list and the read is skipped, since it
// is genuinely gone.
//
// #1012: the prefix is normalized, the legacy "/uploads/" and "<p>//uploads/"
// locations are listed too, and the upload ID is the segment right after the
// list prefix, so a prefix with its own "uploads" segment parses correctly.
func ListAllManifests(ctx context.Context, s3Client *s3.Client, bucket, prefix string) ([]*Manifest, error) {
	manifests, _, err := listAllManifests(ctx, s3Client, bucket, prefix, plaintextManifests)
	return manifests, err
}

// ListAllManifestsWithDecryption is ListAllManifests that also reads encrypted
// manifests, decrypting them with kmsClient, as sync's own lookup does.
func ListAllManifestsWithDecryption(ctx context.Context, s3Client *s3.Client, kmsClient encryption.KMSClient,
	bucket, prefix string) ([]*Manifest, error) {
	manifests, _, err := ListAllManifestsWithSources(ctx, s3Client, kmsClient, bucket, prefix)
	return manifests, err
}

// ListAllManifestsWithSources is ListAllManifestsWithDecryption, also
// returning, by upload ID, the manifest object each manifest it returns was
// read from, with the ETag S3 gave that object (ManifestSource.ETag, "" when
// S3 gave none). #1978: a sync lists the objects of the version it builds on
// after it read the version's manifest here, and holds that ETag for it, so
// a rewrite of the manifest between the two is seen at the write.
func ListAllManifestsWithSources(ctx context.Context, s3Client *s3.Client, kmsClient encryption.KMSClient,
	bucket, prefix string) ([]*Manifest, map[string]ManifestSource, error) {
	return listAllManifests(ctx, s3Client, bucket, prefix, decryptingManifests(kmsClient))
}

// manifestReader is how a lister reads the final manifests it finds.
type manifestReader struct {
	encrypted bool                 // also list and read encrypted manifests
	kmsClient encryption.KMSClient // decrypts them; nil makes each one unreadable
}

// plaintextManifests reads plaintext final manifests only.
var plaintextManifests = manifestReader{}

// decryptingManifests also reads encrypted final manifests, with kmsClient.
func decryptingManifests(kmsClient encryption.KMSClient) manifestReader {
	return manifestReader{encrypted: true, kmsClient: kmsClient}
}

// kind reports whether name is a final manifest this reader reads, and
// whether it is an encrypted one.
func (r manifestReader) kind(name string) (isManifest, encrypted bool) {
	switch name {
	case ManifestFileNameGZ, ManifestFileName:
		return true, false
	case EncryptedManifestFileNameGZ, EncryptedManifestFileName:
		return r.encrypted, true
	}
	return false, false
}

// download reads upload uploadID's manifest, and reports the object it read
// and that object's ETag (#1978). Only an upload listed with an encrypted
// manifest takes the decrypting read, which tries the encrypted names first,
// so listing plaintext uploads costs no extra requests.
func (r manifestReader) download(ctx context.Context, s3Client *s3.Client, bucket, prefix, uploadID string,
	encrypted bool) (*Manifest, ManifestSource, error) {
	opts := DownloadOptions{ETag: true}
	if encrypted {
		return DownloadFromS3WithOptions(ctx, s3Client, r.kmsClient, bucket, prefix, uploadID, opts)
	}
	return DownloadPlaintextWithOptions(ctx, s3Client, bucket, prefix, uploadID, opts)
}

func listAllManifests(ctx context.Context, s3Client *s3.Client, bucket, prefix string,
	r manifestReader) ([]*Manifest, map[string]ManifestSource, error) {
	var ids []string
	seen := make(map[string]bool)
	encrypted := make(map[string]bool)
	listPrefixes := UploadsPrefixes(prefix)
	for _, listPrefix := range listPrefixes {
		paginator := s3list.NewListObjectsV2Paginator(s3Client, &s3.ListObjectsV2Input{
			Bucket: aws.String(bucket),
			Prefix: aws.String(listPrefix),
		})
		for paginator.HasMorePages() {
			page, err := paginator.NextPage(ctx)
			if err != nil {
				return nil, nil, fmt.Errorf("failed to list S3 objects: %w", err)
			}
			for _, obj := range page.Contents {
				uploadID, name, ok := UploadIDFromKey(listPrefix, aws.ToString(obj.Key))
				if !ok {
					continue
				}
				isManifest, isEncrypted := r.kind(name)
				if !isManifest {
					continue
				}
				encrypted[uploadID] = encrypted[uploadID] || isEncrypted
				// An upload with both manifest.json.gz and manifest.json is one upload.
				if !seen[uploadID] {
					seen[uploadID] = true
					ids = append(ids, uploadID)
				}
			}
		}
	}

	var manifests []*Manifest
	srcs := make(map[string]ManifestSource, len(ids))
	var unreadable []UnreadableManifest
	for _, uploadID := range ids {
		manifest, src, err := r.download(ctx, s3Client, bucket, prefix, uploadID, encrypted[uploadID])
		if err != nil {
			if isNotFound(err) {
				continue // deleted since the list
			}
			unreadable = append(unreadable, UnreadableManifest{UploadID: uploadID, Err: err})
			continue
		}
		manifests = append(manifests, manifest)
		srcs[uploadID] = src
	}

	if len(unreadable) > 0 {
		dependentsOfUnreadable(unreadable, manifests)
		return manifests, srcs, &UnreadableManifestsError{Bucket: bucket, ListPrefix: listPrefixes[0], Manifests: unreadable}
	}
	return manifests, srcs, nil
}

// chainStop is where the walk of a readable manifest's chain stopped at a
// manifest that can't be read: that upload, and how many versions back.
type chainStop struct {
	m    *Manifest
	at   string
	back int
}

// stopAt is where the walk back from a version's parent stopped: at at, the
// upload that can't be read, back versions back, or nowhere when at is "".
type stopAt struct {
	at   string
	back int
}

// next is s for the version one further down the chain.
func (s stopAt) next() stopAt {
	if s.at == "" {
		return s
	}
	return stopAt{at: s.at, back: s.back + 1}
}

// dependentsOfUnreadable sets the Dependents and MaybeDependents of each
// unreadable manifest, from the chains of the readable ones (#1849 review
// round 3). A chain is walked back to the first manifest it can't read: its
// version builds on that one, and on none or any of the others, which can't
// be told. A chain that ends, or reaches a manifest that isn't listed, runs
// through none of them. As DependentUploads, the walk guards against a cycle.
//
// Round 4: each version's chain was walked back on its own, and every
// unreadable manifest held every other one's possible dependents, so at
// 10000 manifests of each it took 5.8 s and 10.7 GiB, and a NAS container
// was OOM-killed instead of printing the refusal. A version's stop is now
// its parent's, one further back, so each chain is walked once, and
// MaybeDependents names at most MaxNamedSkipped.
func dependentsOfUnreadable(unreadable []UnreadableManifest, readable []*Manifest) {
	byID := make(map[string]*Manifest, len(readable))
	for _, m := range readable {
		if m != nil && m.UploadID != "" {
			byID[m.UploadID] = m
		}
	}
	isUnreadable := make(map[string]bool, len(unreadable))
	for _, u := range unreadable {
		isUnreadable[u.UploadID] = true
	}
	// stopOf is the stop of each listed version, once its chain is walked.
	stopOf := make(map[string]stopAt, len(byID))
	visited := map[string]bool{}
	var path []*Manifest
	walk := func(m *Manifest) stopAt {
		if s, ok := stopOf[m.UploadID]; ok && byID[m.UploadID] == m {
			return s
		}
		path = path[:0]
		clear(visited)
		var s stopAt // of the last version on path
		for cur := m; ; {
			path = append(path, cur)
			prev := cur.PreviousManifestID
			if prev == "" {
				break
			}
			if isUnreadable[prev] {
				s = stopAt{at: prev, back: 1}
				break
			}
			parent, ok := byID[prev]
			if !ok {
				break
			}
			if done, ok := stopOf[prev]; ok {
				s = done.next()
				break
			}
			if visited[prev] {
				break // a cycle, which runs through none
			}
			visited[prev] = true
			cur = parent
		}
		for i := len(path) - 1; i >= 0; i-- {
			if v := path[i]; byID[v.UploadID] == v {
				stopOf[v.UploadID] = s
			}
			if i > 0 {
				s = s.next()
			}
		}
		return s
	}
	var stops []chainStop
	for _, m := range readable {
		if m == nil {
			continue
		}
		if s := walk(m); s.at != "" {
			stops = append(stops, chainStop{m: m, at: s.at, back: s.back})
		}
	}
	// The furthest down a chain first, which a delete of the versions given
	// up must go in, then the latest created, then by ID.
	slices.SortStableFunc(stops, func(a, b chainStop) int {
		if c := cmp.Compare(b.back, a.back); c != 0 {
			return c
		}
		if c := b.m.CreatedAt.Compare(a.m.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(b.m.UploadID, a.m.UploadID)
	})
	dependents := make(map[string][]string, len(unreadable))
	for _, s := range stops {
		dependents[s.at] = append(dependents[s.at], s.m.UploadID)
	}
	for i := range unreadable {
		id := unreadable[i].UploadID
		unreadable[i].Dependents = dependents[id]
		unreadable[i].MaybeDependentCount = len(stops) - len(dependents[id])
		// The stops at id before MaxNamedSkipped others are found are at
		// most id's own, so the scans together read each stop about once.
		for _, s := range stops {
			if len(unreadable[i].MaybeDependents) == MaxNamedSkipped {
				break
			}
			if s.at != id {
				unreadable[i].MaybeDependents = append(unreadable[i].MaybeDependents, s.m.UploadID)
			}
		}
	}
}

// SummaryString returns a human-readable summary of delta results
func (d *DeltaResult) SummaryString() string {
	return fmt.Sprintf("New: %d, Modified: %d, Deleted: %d, Same: %d",
		len(d.New), len(d.Modified), len(d.Deleted), len(d.Same))
}

// TotalChanges returns the count of files that need to be synced (new + modified)
func (d *DeltaResult) TotalChanges() int {
	return len(d.New) + len(d.Modified)
}

// HasChanges reports whether the delta needs a new version: files to upload,
// or deletions to record. Deleted is filled only under --track-deletes. A cycle
// whose only change was a deletion used to count as unchanged, so it recorded
// nothing and restoring the latest version brought the file back (#1018).
func (d *DeltaResult) HasChanges() bool {
	return d.TotalChanges() > 0 || len(d.Deleted) > 0
}

// DefaultMaxDeletePercent is the share of the previous version's files a sync
// may record deleted before it is refused (#1450), as rsync's --max-delete
// refuses. A source that is partly missing, such as a share with one of its
// sub-mounts gone or a tree that is still being restored, loses many files at
// once and looks like a deletion. Half the files in one version is rare for a
// backup source and almost never deliberate without the operator knowing, so a
// sync that records more than that stops and asks.
const DefaultMaxDeletePercent = 50

// DeletionGuard is what a sync checks before it records a version (#1450). An
// empty source and a mass deletion look the same to delta detection as a real
// deletion, and with --track-deletes they record every file deleted, which a
// later dataset prune turns into deleted data.
type DeletionGuard struct {
	// AllowEmptySource lets a scan that finds no files go ahead: a first sync
	// of an empty directory stores nothing, and a later one records every file
	// of the previous version deleted (under --track-deletes). Without it both
	// are refused, since an unmounted share's mount point and the directory
	// Docker creates for a missing bind-mount source are empty.
	AllowEmptySource bool
	// MaxDeletePercent is the largest share of the previous version's files,
	// 1 to 100, that one version may record deleted. 0 means
	// DefaultMaxDeletePercent, and 100 turns the cap off.
	MaxDeletePercent int
	// EmptySourceOptIn and MaxDeleteOptIn name the opt-ins, for the error:
	// a flag for sync, a config key for ghostship. Empty names the flags.
	EmptySourceOptIn, MaxDeleteOptIn string
}

// Check returns an *EmptySourceError or a *DeletionCapError when a sync of
// root must not go ahead, and nil otherwise. scanned is how many files the
// scan found, previous the dataset the delta was computed against (nil for a
// first or forced sync), and delta the delta.
func (g DeletionGuard) Check(root string, scanned int, previous *Manifest, delta *DeltaResult) error {
	prevFiles := 0
	prevID := ""
	if previous != nil {
		prevFiles = distinctPaths(previous.Files)
		prevID = previous.UploadID
	}
	if scanned == 0 {
		if g.AllowEmptySource {
			return nil
		}
		return &EmptySourceError{Root: root, PreviousFiles: prevFiles, PreviousUploadID: prevID, OptIn: g.emptyOptIn()}
	}
	pct := g.maxPercent()
	if delta == nil || prevFiles == 0 || pct >= 100 {
		return nil
	}
	if n := len(delta.Deleted); n*100 > pct*prevFiles {
		return &DeletionCapError{Root: root, Deleted: n, PreviousFiles: prevFiles, MaxPercent: pct, OptIn: g.maxDeleteOptIn()}
	}
	return nil
}

// CheckFull is Check for a full version: one that builds on no earlier
// version but takes the place of replaced, the dataset as of its newest
// version, as that dataset's newest (#1639). `sync --force` uploads one; a
// ghostship writer's, after its expired manifest cache entry couldn't be
// re-validated (#1757) or its cached version was deleted, is checked by
// CheckScan. It records only the files the
// scan finds, so every file of
// replaced it leaves out drops out of the dataset from it on, with
// --track-deletes or without, and a later dataset prune deletes their data.
// Those files count as Check counts a version's deletions; Check alone saw no
// previous version, so a partly mounted source became the dataset's newest
// version. local is the scan. A nil replaced is a first sync, so only an
// empty source is refused.
func (g DeletionGuard) CheckFull(root string, local []FileInfo, replaced *Manifest) error {
	if replaced == nil {
		return g.Check(root, len(local), nil, nil)
	}
	err := g.Check(root, len(local), replaced, &DeltaResult{Deleted: leftOut(local, replaced)})
	var capErr *DeletionCapError
	if errors.As(err, &capErr) {
		capErr.Full, capErr.PreviousUploadID = true, replaced.UploadID
	}
	return err
}

// LeftOut returns the paths, as replaced records them, of the files of
// replaced, a dataset, that a full version of local leaves out of it: what
// CheckFull counts, for a caller that names them (#1757). nil for a nil
// replaced.
func LeftOut(local []FileInfo, replaced *Manifest) []string {
	if replaced == nil {
		return nil
	}
	return leftOut(local, replaced)
}

// leftOut returns the paths, as replaced records them, of its files that
// local doesn't hold, a split file's once, matched as ComputeDelta matches
// them.
func leftOut(local []FileInfo, replaced *Manifest) []string {
	have := make(map[string]bool, len(local))
	for i := range local {
		if !local[i].IsDir {
			have[deltaKey(local[i].Path)] = true
		}
	}
	seen := make(map[string]bool, len(replaced.Files))
	var out []string
	place := SourceRelative(replaced)
	for i := range replaced.Files {
		f := &replaced.Files[i]
		rel, _ := place(f.Path)
		k := deltaKey(rel)
		if have[k] || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, f.Path)
	}
	return out
}

// CheckScan is CheckFull for an unattended writer (#1639 review): a full
// version a ghostship writer uploads when its expired manifest cache entry
// couldn't be re-validated (#1757), or when the version it cached was deleted, is checked against the anchor of
// the writer's record, anchor at anchorAt: the count its last full version
// found, or the most any cycle found since. It isn't checked against the
// dataset. A writer that doesn't track deletes keeps every path it ever saw in
// its dataset, so a drop folder whose files came and went was refused at every
// expiry, and its backups stopped. Its own recent count is what tells a source
// that just lost files from one whose files came and went. record names the
// file the count is kept in, the way past a real loss. An empty scan is
// Check's to judge, as it is for an incremental version.
func (g DeletionGuard) CheckScan(root string, scanned, anchor int, anchorAt time.Time, record string) error {
	if scanned == 0 {
		return g.Check(root, scanned, nil, nil)
	}
	if g.WithinCap(scanned, anchor) {
		return nil
	}
	return g.ScanDrop(root, scanned, anchor, anchorAt, record)
}

// ScanDrop is the DeletionCapError for a scan of root that found scanned
// files, below anchor, the anchor at anchorAt of a writer's record kept in
// record (#1639 review). CheckScan returns it for a full version, and a
// ghostship cycle that goes ahead words its heartbeat warning from it, so the
// two can't disagree. It doesn't judge: callers check WithinCap first.
func (g DeletionGuard) ScanDrop(root string, scanned, anchor int, anchorAt time.Time, record string) *DeletionCapError {
	return &DeletionCapError{Root: root, Deleted: anchor - scanned, PreviousFiles: anchor, MaxPercent: g.maxPercent(),
		OptIn: g.maxDeleteOptIn(), Full: true, LastScanAt: anchorAt, LastScanRecord: record}
}

// WithinCap reports whether a scan that found scanned files is within the
// cap of lastFiles, the count found before: whether no more than
// MaxDeletePercent of them are gone. A writer's LastScan record moves only by
// a scan within the cap of its anchor, so a source that drops by more from
// it, at once or in steps, keeps the count it had (#1639 review).
func (g DeletionGuard) WithinCap(scanned, lastFiles int) bool {
	pct := g.maxPercent()
	return pct >= 100 || scanned >= lastFiles || (lastFiles-scanned)*100 <= pct*lastFiles
}

// maxPercent is MaxDeletePercent, or DefaultMaxDeletePercent when it is unset.
func (g DeletionGuard) maxPercent() int {
	if g.MaxDeletePercent <= 0 {
		return DefaultMaxDeletePercent
	}
	return g.MaxDeletePercent
}

func (g DeletionGuard) emptyOptIn() string {
	if g.EmptySourceOptIn != "" {
		return g.EmptySourceOptIn
	}
	return "--allow-empty-source"
}

func (g DeletionGuard) maxDeleteOptIn() string {
	if g.MaxDeleteOptIn != "" {
		return g.MaxDeleteOptIn
	}
	return "--max-delete-percent"
}

// distinctPaths counts the files in entries, a split file's parts once.
func distinctPaths(entries []FileEntry) int {
	seen := make(map[string]bool, len(entries))
	for i := range entries {
		seen[filepath.ToSlash(entries[i].Path)] = true
	}
	return len(seen)
}

// EmptySourceError is a sync refused because its source holds no files
// (#1450). When the previous version holds files, the sync would have
// recorded every one of them deleted under --track-deletes, and reported no
// changes without it. A first sync of an empty directory reported everything
// up to date and stored nothing.
type EmptySourceError struct {
	Root string
	// PreviousFiles is how many files the previous version holds; 0 for a
	// first sync.
	PreviousFiles    int
	PreviousUploadID string
	// OptIn names the option that lets the sync go ahead.
	OptIn string
}

func (e *EmptySourceError) Error() string {
	if e.PreviousFiles == 0 {
		return fmt.Sprintf("source directory %s holds no files, so there is nothing to back up. If it is a mount point, "+
			"check that the share is mounted (in a container, that the bind mount's source exists). If an empty "+
			"directory is expected here, pass %s", e.Root, e.OptIn)
	}
	return fmt.Sprintf("source directory %s holds no files, but the previous version of its dataset (upload %s) holds %d; "+
		"refusing to sync. An unmounted share, or a container bind mount whose source is missing, looks exactly like this, "+
		"and with delete tracking this sync would record every file deleted, which a later dataset prune turns into "+
		"deleted data. Mount the source; if the directory really is empty now, pass %s",
		e.Root, e.PreviousUploadID, e.PreviousFiles, e.OptIn)
}

// DeletionCapError is a sync refused because it would record more than
// MaxPercent of the previous version's files deleted (#1450), or, as a full
// version, leave them out (#1639).
type DeletionCapError struct {
	Root          string
	Deleted       int
	PreviousFiles int
	MaxPercent    int
	// OptIn names the option that raises the cap.
	OptIn string
	// Full is set for a full version (DeletionGuard.CheckFull), which leaves
	// the files out rather than recording them deleted; PreviousUploadID is
	// then the newest version of the dataset it replaces.
	Full             bool
	PreviousUploadID string
	// LastScanRecord, set by DeletionGuard.CheckScan and ScanDrop, is the
	// file that records PreviousFiles, the anchor of the writer's count: what
	// its last full version found, or the most a cycle found since, at
	// LastScanAt. The refused version was checked against that count rather
	// than against the dataset.
	LastScanRecord string
	LastScanAt     time.Time
	// UnusableRecord, set on a Full refusal, is the file that records the
	// writer's count but can't be used, so the version was checked against
	// the dataset (#1923). Deleting it is the way past for a source whose
	// files are really gone, as it is for LastScanRecord.
	UnusableRecord string
	// CapOnce, when set, says why the way past the refusal is to raise the
	// cap for one cycle and not to delete a record (#1928 review round 2):
	// there is none to delete, or deleting it leaves the check as it is.
	CapOnce string
}

// capOnceWay is the way past a refusal whose cap is to be raised for one
// cycle, for why (DeletionCapError.CapOnce).
func (e *DeletionCapError) capOnceWay() string {
	return fmt.Sprintf("raise the cap with %s for this one cycle (100 turns it off), and put it back once the full "+
		"version is written: %s", e.OptIn, e.CapOnce)
}

// LastScanReset says how to delete LastScanRecord, the way past a refusal
// for a source whose files are really gone (#1639 review). In the container
// the compose.yaml `ghostship init` writes runs, the record's path is in the
// container's cargoship-state volume, not on the host, so it is deleted
// through `docker compose exec`. The path is absolute, since the commands
// run from another directory (round 4), and quoted for a shell.
func (e *DeletionCapError) LastScanReset() string {
	return recordRemoval("the record of that count", e.LastScanRecord)
}

// UnusableRecordReset is LastScanReset for UnusableRecord (#1923).
func (e *DeletionCapError) UnusableRecordReset() string {
	return recordRemoval("the record of how many files this writer's cycles found, which can't be used", e.UnusableRecord)
}

// recordRemoval says how to delete record, which what names.
func recordRemoval(what, record string) string {
	// A record path rooted with "/" is kept as it is: it is the agent's
	// own path, and a container's on a Windows host, where filepath.Abs
	// would give it the host's drive (#1639 round 4).
	if !filepath.IsAbs(record) && !strings.HasPrefix(record, "/") {
		if abs, err := filepath.Abs(record); err == nil {
			record = abs
		}
	}
	// #2046: quoted for the agent's shell (shellarg.RemoveCommand): POSIX,
	// as in the compose container, or PowerShell on Windows, where the
	// agent runs without compose.
	rm := shellarg.RemoveCommand(record)
	if runtime.GOOS == "windows" {
		return fmt.Sprintf("delete %s, with `%s` in PowerShell", what, rm)
	}
	return fmt.Sprintf("delete %s, with `docker compose exec ghostship %s` from the directory "+
		"that holds the compose.yaml `ghostship init` wrote, or with `%s` on a host that runs the agent without compose",
		what, rm, rm)
}

// Percent is Deleted as a percentage of PreviousFiles, rounded up, so a
// share over the cap never reads as at or under it (#1639 round 4): 101 of
// 200 is 51%, not 50%.
func (e *DeletionCapError) Percent() int {
	if e.PreviousFiles <= 0 {
		return 0
	}
	return (e.Deleted*100 + e.PreviousFiles - 1) / e.PreviousFiles
}

func (e *DeletionCapError) Error() string {
	if e.LastScanRecord != "" {
		way := fmt.Sprintf("%s: the next cycle uploads the full version and records the count it finds. Or raise the "+
			"cap with %s (100 turns it off)", e.LastScanReset(), e.OptIn)
		if e.CapOnce != "" {
			way = e.capOnceWay()
		}
		return fmt.Sprintf("refusing to upload a full version of %s: its scan found %s, %d fewer than the %d this "+
			"writer's cycles found at %s (%d%%, over the %d%% cap). A full version builds on no earlier version, so the "+
			"files it leaves out drop out of the dataset from it on, and a later dataset prune deletes their data. Check "+
			"that %s is fully mounted (in a container, that every bind mount's source exists), and whether new "+
			"exclude_patterns leave the files out. If they are really gone, %s",
			e.Root, countNoun(int64(e.PreviousFiles-e.Deleted), "file", "files"), e.Deleted, e.PreviousFiles,
			e.LastScanAt.UTC().Format(time.RFC3339),
			e.Percent(), e.MaxPercent, e.Root, way)
	}
	if e.Full {
		way := fmt.Sprintf("raise the cap with %s (100 turns it off)", e.OptIn)
		if e.CapOnce != "" {
			way = e.capOnceWay()
		}
		if e.UnusableRecord != "" {
			// #1923: the dataset stood in for a count that can't be used.
			way = fmt.Sprintf("%s: it was checked against the dataset for want of that count, and the next cycle "+
				"uploads the full version and records the count it finds. Or %s", e.UnusableRecordReset(), way)
		}
		return fmt.Sprintf("refusing to upload a full version of %s without %d of the %d files of the version it replaces "+
			"(upload %s; %d%%, over the %d%% cap). A full version builds on no earlier version, so the files it leaves "+
			"out drop out of the dataset from it on, with or without delete tracking, and a later dataset prune deletes "+
			"their data. A source that is partly missing, such as a share with a sub-mount gone, looks like this. So do "+
			"a file renamed only in case, new excludes, files deleted by a sync without --track-deletes (the dataset "+
			"still holds them), and a chain whose versions were synced from different source roots (#1713). Check the "+
			"source; if those files are really gone, %s",
			e.Root, e.Deleted, e.PreviousFiles, e.PreviousUploadID, e.Percent(), e.MaxPercent, way)
	}
	return fmt.Sprintf("refusing to record %d of the %d files in the previous version of %s deleted (%d%%, over the %d%% cap). "+
		"A source that is partly missing, such as a share with a sub-mount gone, looks like a mass deletion, and a later "+
		"dataset prune turns recorded deletions into deleted data. Check the source; if the deletions are real, raise "+
		"the cap with %s (100 turns it off)",
		e.Deleted, e.PreviousFiles, e.Root, e.Percent(), e.MaxPercent, e.OptIn)
}

// GetChangedFiles returns all files that need to be uploaded (new + modified)
func (d *DeltaResult) GetChangedFiles() []FileInfo {
	changed := make([]FileInfo, 0, len(d.New)+len(d.Modified))
	changed = append(changed, d.New...)
	changed = append(changed, d.Modified...)
	return changed
}

// SyncPlan represents a plan for incremental sync operation (Issue #148)
type SyncPlan struct {
	SourcePath         string       // Local path being synced
	PreviousManifest   *Manifest    // Previous manifest (nil for first sync)
	Delta              *DeltaResult // Files that need to be synced
	IsFirstSync        bool         // True if no previous manifest exists
	PreviousManifestID string       // Upload ID of previous manifest
	EstimatedDataSize  int64        // Estimated total size of files to upload
}

// PrepareSyncPlan analyzes the current state and prepares a sync plan (Issue #148)
// This is the main entry point for incremental sync planning
func PrepareSyncPlan(ctx context.Context, s3Client *s3.Client, bucket, prefix, sourcePath string, opts *SyncOptions) (*SyncPlan, error) {
	if opts == nil {
		opts = &SyncOptions{}
	}

	plan := &SyncPlan{
		SourcePath: sourcePath,
	}

	// Find latest manifest for this source path
	previousManifest, err := FindLatestManifestForSource(ctx, s3Client, bucket, prefix, sourcePath)
	if err != nil {
		return nil, fmt.Errorf("failed to find previous manifest: %w", err)
	}

	plan.PreviousManifest = previousManifest
	plan.IsFirstSync = (previousManifest == nil)

	if previousManifest != nil {
		plan.PreviousManifestID = previousManifest.UploadID
	}

	// Scan local filesystem
	tree, err := ScanLocalTree(sourcePath, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to scan local files: %w", err)
	}

	// Compute delta against previous manifest. #1864: with the entries the
	// scan skipped, as sync and ghostship run compute it, so a file that is
	// now a link isn't taken for a deleted one.
	deltaOpts := *opts
	if deltaOpts.SkippedPaths == nil {
		deltaOpts.SkippedPaths = tree.SkippedPaths
	}
	delta, err := ComputeDelta(tree.Files, previousManifest, &deltaOpts)
	if err != nil {
		return nil, fmt.Errorf("failed to compute delta: %w", err)
	}

	plan.Delta = delta

	// Calculate estimated data size
	for _, file := range delta.GetChangedFiles() {
		plan.EstimatedDataSize += file.Size
	}

	return plan, nil
}

// Summary returns a human-readable summary of the sync plan
func (sp *SyncPlan) Summary() string {
	if sp.IsFirstSync {
		return fmt.Sprintf("First sync: uploading all files (%d files, %d bytes)",
			sp.Delta.TotalChanges(), sp.EstimatedDataSize)
	}

	return fmt.Sprintf("Incremental sync: %s (estimated size: %d bytes, previous manifest: %s)",
		sp.Delta.SummaryString(), sp.EstimatedDataSize, sp.PreviousManifestID)
}
