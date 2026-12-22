// Package extraction provides streaming decompression and extraction from S3 archives
package extraction

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/klauspost/compress/zstd"

	"github.com/scttfrdmn/cargoship/internal/zstdlimit"
)

// S3GetObjectAPI defines the interface for S3 GetObject operation
// This interface allows for easier testing by enabling mock implementations
type S3GetObjectAPI interface {
	GetObject(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

// CompressionFormat represents the compression format of the archive
type CompressionFormat int

const (
	// CompressionAuto auto-detects compression format from file extension
	CompressionAuto CompressionFormat = iota
	// CompressionGzip for .tar.gz, .tgz files
	CompressionGzip
	// CompressionZstd for .tar.zst files
	CompressionZstd
	// CompressionNone for uncompressed .tar files
	CompressionNone
)

// ExtractorConfig configures the archive extractor
type ExtractorConfig struct {
	// S3 configuration
	S3Client S3GetObjectAPI // AWS S3 client (can be *s3.Client or mock)
	Bucket   string         // S3 bucket name
	Key      string         // S3 object key

	// Extraction configuration
	OutputDir           string            // Output directory for extracted files
	CompressionFormat   CompressionFormat // Compression format (auto-detect if not specified)
	OverwriteExisting   bool              // Overwrite existing files (default: false)
	PreservePermissions bool              // Preserve file permissions from archive (default: true)

	// Progress reporting
	ProgressCallback func(ExtractProgress) // Optional callback for progress updates
}

// ExtractProgress represents extraction progress information
type ExtractProgress struct {
	CurrentFile    string        // Currently extracting file
	FilesExtracted int           // Total files extracted so far
	BytesExtracted int64         // Total bytes extracted so far
	TotalFiles     int           // Total files in archive (if known)
	ElapsedTime    time.Duration // Elapsed time since extraction started
}

// Extractor handles streaming extraction from S3 archives
type Extractor struct {
	config    *ExtractorConfig
	startTime time.Time
	stats     ExtractionStats
}

// ExtractionStats contains statistics about the extraction operation
type ExtractionStats struct {
	FilesExtracted int           // Total files extracted
	BytesExtracted int64         // Total bytes extracted
	Duration       time.Duration // Total extraction duration
	SkippedFiles   int           // Files skipped (already exist)
	ErrorCount     int           // Number of errors encountered

	// HardLinksExtracted counts hard-link entries, restored as files (#911).
	HardLinksExtracted int
	// SymlinksExtracted counts symbolic-link entries.
	SymlinksExtracted int
	// UnsupportedEntries counts entries not extracted (devices, FIFOs, ...), and
	// UnsupportedExamples names up to 20 of them. A caller about to delete the
	// source archive must treat any as data it would lose (#911).
	UnsupportedEntries  int
	UnsupportedExamples []string
}

// NewExtractor creates a new archive extractor
func NewExtractor(config *ExtractorConfig) (*Extractor, error) {
	if config == nil {
		return nil, fmt.Errorf("config cannot be nil")
	}
	if config.S3Client == nil {
		return nil, fmt.Errorf("S3Client cannot be nil")
	}
	if config.Bucket == "" {
		return nil, fmt.Errorf("bucket cannot be empty")
	}
	if config.Key == "" {
		return nil, fmt.Errorf("key cannot be empty")
	}
	if config.OutputDir == "" {
		return nil, fmt.Errorf("output directory cannot be empty")
	}

	// Auto-detect compression format from file extension if not specified
	if config.CompressionFormat == CompressionAuto {
		config.CompressionFormat = detectCompressionFormat(config.Key)
	}

	// Default: preserve permissions
	if !config.OverwriteExisting {
		config.PreservePermissions = true
	}

	return &Extractor{
		config: config,
	}, nil
}

// Extract performs streaming extraction from S3 to local filesystem
func (e *Extractor) Extract(ctx context.Context) (*ExtractionStats, error) {
	e.startTime = time.Now()

	// Download from S3
	result, err := e.config.S3Client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: &e.config.Bucket,
		Key:    &e.config.Key,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get S3 object: %w", err)
	}
	defer func() { _ = result.Body.Close() }()

	// Create decompressor based on format
	reader, err := e.createDecompressor(result.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to create decompressor: %w", err)
	}
	defer e.closeReader(reader)

	// Create tar reader
	tarReader := tar.NewReader(reader)

	// #341: every filesystem write below goes through this root, so a symlinked
	// component inside OutputDir — pre-existing, or planted by an earlier entry in
	// this same archive — is refused rather than followed.
	if err := os.MkdirAll(e.config.OutputDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create output directory: %w", err)
	}
	root, err := os.OpenRoot(e.config.OutputDir)
	if err != nil {
		return nil, fmt.Errorf("failed to open output directory: %w", err)
	}
	defer func() { _ = root.Close() }()

	// Extract files from tar archive
	if err := e.extractFiles(ctx, tarReader, root); err != nil {
		return nil, fmt.Errorf("extraction failed: %w", err)
	}

	e.stats.Duration = time.Since(e.startTime)
	return &e.stats, nil
}

// createDecompressor creates the appropriate decompressor based on format
func (e *Extractor) createDecompressor(r io.Reader) (io.ReadCloser, error) {
	switch e.config.CompressionFormat {
	case CompressionGzip:
		return gzip.NewReader(r)
	case CompressionZstd:
		// #2303: an archive a user migrates may come from the zstd CLI, whose
		// --long and --ultra windows reach 128 MiB, so it is bounded at
		// zstdlimit.ForeignWindow, not at the window CargoShip writes. Its
		// first frame's window is read first, for the error a larger one
		// fails with.
		br := bufio.NewReader(r)
		hdr, _ := br.Peek(zstdlimit.MaxFrameHeader)
		window, _ := zstdlimit.FrameWindow(hdr)
		decoder, err := zstdlimit.NewForeignReader(br)
		if err != nil {
			return nil, fmt.Errorf("failed to create zstd decoder: %w", err)
		}
		return &foreignZstd{dec: decoder, window: window}, nil
	case CompressionNone:
		return io.NopCloser(r), nil
	default:
		return nil, fmt.Errorf("unsupported compression format: %v", e.config.CompressionFormat)
	}
}

// foreignZstd is a migrated archive's zstd decoder (#2303). A read that
// fails for a frame's window, above zstdlimit.ForeignWindow, says so and
// what to do (zstdlimit.ForeignWindowError), and Close releases the decoder.
type foreignZstd struct {
	dec    *zstd.Decoder
	window uint64 // what the archive's first frame declares, or 0
}

// Read implements io.Reader.
func (z *foreignZstd) Read(p []byte) (int, error) {
	n, err := z.dec.Read(p)
	if err != nil && err != io.EOF {
		err = zstdlimit.ForeignWindowError(err, z.window)
	}
	return n, err
}

// Close releases the decoder.
func (z *foreignZstd) Close() error {
	z.dec.Close()
	return nil
}

// closeReader safely closes the reader if it implements io.Closer
func (e *Extractor) closeReader(r io.Reader) {
	if closer, ok := r.(io.Closer); ok {
		_ = closer.Close()
	}
}

// extractFiles extracts all files from the tar archive. All writes are performed
// relative to root, which confines them to OutputDir. (#341)
func (e *Extractor) extractFiles(ctx context.Context, tarReader *tar.Reader, root *os.Root) error {
	for {
		// Check context cancellation
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		// Read next tar entry
		header, err := tarReader.Next()
		if err == io.EOF {
			break // End of archive
		}
		if err != nil {
			e.stats.ErrorCount++
			return fmt.Errorf("failed to read tar header: %w", err)
		}

		// Extract the file
		if err := e.extractFile(tarReader, header, root); err != nil {
			e.stats.ErrorCount++
			return fmt.Errorf("failed to extract %s: %w", header.Name, err)
		}

		// Report progress
		e.reportProgress(header.Name)
	}

	return nil
}

// extractFile extracts a single file from the tar archive.
//
// Containment is enforced in two layers. The lexical check below rejects an
// obviously hostile archive entry ("../evil") with a clear diagnostic naming the
// entry. The root passed to the creators is what actually guarantees containment:
// it re-validates every path component at open time, so a symlink in OutputDir
// cannot redirect a write out of it. The lexical check alone cannot see symlinks,
// which is the defect in #341.
func (e *Extractor) extractFile(tarReader *tar.Reader, header *tar.Header, root *os.Root) error {
	// Construct output path
	outputPath := filepath.Join(e.config.OutputDir, header.Name) // #nosec G305 -- containment is verified immediately below

	// Security: prevent path traversal attacks
	if !strings.HasPrefix(outputPath, filepath.Clean(e.config.OutputDir)+string(os.PathSeparator)) {
		return fmt.Errorf("invalid path: %s (possible path traversal)", header.Name)
	}

	relPath, err := e.relOutputPath(outputPath)
	if err != nil {
		return err
	}

	// Handle different file types
	switch header.Typeflag {
	case tar.TypeDir:
		return e.createDirectory(root, relPath, header)
	case tar.TypeReg:
		return e.createRegularFile(tarReader, root, relPath, header)
	case tar.TypeSymlink:
		if err := e.createSymlink(root, relPath, outputPath, header); err != nil {
			return err
		}
		e.stats.SymlinksExtracted++
		return nil
	case tar.TypeLink:
		// #911: hard links were silently skipped, so an archive's second name
		// for a file vanished and `migrate --delete-original` then deleted the
		// only complete copy.
		return e.createHardLink(root, relPath, header)
	case tar.TypeXGlobalHeader:
		return nil // PAX global metadata, not an entry
	default:
		// Devices, FIFOs and the like can't be extracted. Record them rather
		// than dropping them silently.
		e.stats.UnsupportedEntries++
		if len(e.stats.UnsupportedExamples) < 20 {
			e.stats.UnsupportedExamples = append(e.stats.UnsupportedExamples,
				fmt.Sprintf("%s (type %q)", header.Name, string(header.Typeflag)))
		}
		return nil
	}
}

// relOutputPath converts an absolute output path into a slash-separated path
// relative to OutputDir, for use with the *os.Root methods.
func (e *Extractor) relOutputPath(outputPath string) (string, error) {
	rel, err := filepath.Rel(e.config.OutputDir, outputPath)
	if err != nil {
		return "", fmt.Errorf("failed to relativize %q against output directory: %w", outputPath, err)
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("invalid path: %s (escapes output directory)", outputPath)
	}
	return filepath.ToSlash(rel), nil
}

// mkdirParentsContained creates the parent directories of relPath inside root.
func mkdirParentsContained(root *os.Root, relPath string) error {
	return mkdirContained(root, path.Dir(relPath), 0755)
}

// mkdirContained creates dir and each missing parent inside root, refusing to
// traverse a symlinked component.
//
// root.MkdirAll is not sufficient on its own: os.Root blocks a symlink that
// leaves the root, but a symlink pointing to another path *inside* it is still
// followed. An archive can exploit that in two entries — plant "link" -> "real"
// (a legal relative symlink), then write "link/payload.txt" — and both entries
// pass every lexical check individually. Walking component by component and
// rejecting any symlink closes that, so an extracted path means what it says.
func mkdirContained(root *os.Root, dir string, perm os.FileMode) error {
	if dir == "." || dir == "/" || dir == "" {
		return nil
	}
	var cur string
	for _, comp := range strings.Split(dir, "/") {
		if comp == "" || comp == "." {
			continue
		}
		if cur == "" {
			cur = comp
		} else {
			cur += "/" + comp
		}

		fi, err := root.Lstat(cur)
		if err == nil {
			if fi.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("refusing to write under %s: path component is a symlink", cur)
			}
			if !fi.IsDir() {
				return fmt.Errorf("refusing to write under %s: path component is not a directory", cur)
			}
			continue
		}
		if err := root.Mkdir(cur, perm); err != nil && !os.IsExist(err) {
			return fmt.Errorf("failed to create directory %s: %w", cur, err)
		}
	}
	return nil
}

// createDirectory creates a directory from tar header
func (e *Extractor) createDirectory(root *os.Root, relPath string, header *tar.Header) error {
	// Create directory with permissions
	mode := os.FileMode(0755)
	if e.config.PreservePermissions {
		mode = header.FileInfo().Mode()
	}

	// mode comes from a tar header and carries type bits that Mkdir rejects; keep
	// only the permission bits.
	if err := mkdirContained(root, relPath, mode.Perm()); err != nil {
		return err
	}

	return nil
}

// createRegularFile creates a regular file from tar archive
func (e *Extractor) createRegularFile(tarReader *tar.Reader, root *os.Root, relPath string, header *tar.Header) error {
	// Check if file exists. Lstat, not Stat: a dangling symlink at this path is
	// still an existing entry, and Stat would follow it. (#341)
	if !e.config.OverwriteExisting {
		if _, err := root.Lstat(relPath); err == nil {
			e.stats.SkippedFiles++
			return nil // Skip existing file
		}
	}

	// Create parent directories
	if err := mkdirParentsContained(root, relPath); err != nil {
		return err
	}

	// Refuse to write through a symlink at the leaf. root already blocks a link
	// pointing outside OutputDir; this also rejects one pointing back inside it,
	// because an extraction should write the path the archive named rather than
	// wherever a link happens to lead. (#341)
	fi, err := root.Lstat(relPath)
	if err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to extract %s: destination path is a symlink", relPath)
	}
	// #2749: an entry replaces what is at its path, as GNU tar and bsdtar do,
	// rather than writing into it. Create truncated the inode there, which a
	// hard link an earlier entry made shares with another name, so a later
	// entry rewrote that file too.
	if err == nil && !fi.IsDir() {
		if err := root.Remove(relPath); err != nil {
			return fmt.Errorf("replace %s: %w", relPath, err)
		}
	}

	// Create file. O_EXCL: never an inode that is already there.
	outFile, err := root.OpenFile(relPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return fmt.Errorf("failed to create file: %w", err)
	}

	// Copy file content (bounded memory)
	n, err := io.Copy(outFile, tarReader)
	if err != nil {
		_ = outFile.Close()
		return fmt.Errorf("failed to write file content: %w", err)
	}

	// Set permissions
	if e.config.PreservePermissions {
		if err := outFile.Chmod(header.FileInfo().Mode()); err != nil {
			_ = outFile.Close()
			return fmt.Errorf("failed to set permissions: %w", err)
		}
	}
	// #911: a failed Close (a full disk, a flush error) used to be discarded.
	if err := outFile.Close(); err != nil {
		return fmt.Errorf("failed to write file content: %w", err)
	}

	// Update statistics
	e.stats.FilesExtracted++
	e.stats.BytesExtracted += n

	return nil
}

// createSymlink creates a symbolic link from tar header.
// The symlink target is validated to prevent path traversal via crafted archives (CWE-22).
// outputPath is the absolute form of relPath, used only for target resolution.
// symlinkTargetUnsafe reports whether a tar symlink target must be rejected: it
// is absolute in any OS convention (Unix "/...", Windows "C:\..."/"C:/...", UNC
// "\\..."/"//...") or contains a ".." component. filepath.IsAbs is host-specific,
// so relying on it alone lets a Unix-absolute target slip through on Windows and
// vice versa (#563); this normalizes and checks every convention regardless of
// the host OS.
//
// #1335: a ".." component, not any ".." in the name. A target such as
// "..data/x.txt", the link a Kubernetes ConfigMap mount holds, stays inside and
// is allowed; both separators are split on, so "..\x" is refused on any host.
func symlinkTargetUnsafe(linkname string) bool {
	for _, seg := range strings.FieldsFunc(linkname, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return true
		}
	}
	if filepath.IsAbs(linkname) { // OS-native absolute (incl. Windows C:\, \\)
		return true
	}
	s := filepath.ToSlash(linkname)
	if strings.HasPrefix(s, "/") { // Unix-absolute or //UNC, even on Windows
		return true
	}
	if len(s) >= 2 && s[1] == ':' { // Windows drive letter (e.g. "C:...") on any host
		return true
	}
	return false
}

func (e *Extractor) createSymlink(root *os.Root, relPath, outputPath string, header *tar.Header) error {
	// Validate symlink target: reject absolute paths (in ANY OS convention) and
	// any ".." components. filepath.IsAbs alone is host-OS-specific — on Windows it
	// treats a Unix-absolute target like "/etc/passwd" as relative (#563), so a
	// cross-built archive could smuggle an escaping symlink past a Windows extract.
	if symlinkTargetUnsafe(header.Linkname) {
		return fmt.Errorf("invalid symlink target %q: must be relative and must not contain '..'", header.Linkname)
	}

	// Resolve what the symlink would point to and ensure it stays inside OutputDir.
	resolvedTarget := filepath.Join(filepath.Dir(outputPath), header.Linkname) // #nosec G305 -- containment is verified immediately below
	outputDir := filepath.Clean(e.config.OutputDir) + string(os.PathSeparator)
	if !strings.HasPrefix(filepath.Clean(resolvedTarget)+string(os.PathSeparator), outputDir) {
		return fmt.Errorf("symlink target %q escapes extraction directory", header.Linkname)
	}

	// Create parent directories
	if err := mkdirParentsContained(root, relPath); err != nil {
		return err
	}

	// Remove existing symlink if overwrite is enabled
	if e.config.OverwriteExisting {
		_ = root.Remove(relPath)
	}

	// Create symlink
	if err := root.Symlink(header.Linkname, relPath); err != nil {
		return fmt.Errorf("failed to create symlink: %w", err)
	}

	return nil
}

// reportProgress reports extraction progress via callback
func (e *Extractor) reportProgress(currentFile string) {
	if e.config.ProgressCallback == nil {
		return
	}

	progress := ExtractProgress{
		CurrentFile:    currentFile,
		FilesExtracted: e.stats.FilesExtracted,
		BytesExtracted: e.stats.BytesExtracted,
		ElapsedTime:    time.Since(e.startTime),
	}

	e.config.ProgressCallback(progress)
}

// detectCompressionFormat detects compression format from file extension
func detectCompressionFormat(key string) CompressionFormat {
	lower := strings.ToLower(key)

	if strings.HasSuffix(lower, ".tar.gz") || strings.HasSuffix(lower, ".tgz") {
		return CompressionGzip
	}
	if strings.HasSuffix(lower, ".tar.zst") {
		return CompressionZstd
	}
	if strings.HasSuffix(lower, ".tar") {
		return CompressionNone
	}

	// Default to gzip for unknown extensions
	return CompressionGzip
}

// GetStats returns extraction statistics
func (e *Extractor) GetStats() ExtractionStats {
	return e.stats
}

// createHardLink restores a hard-link entry. The target must be a regular file
// already extracted inside OutputDir. A real hard link is made where the
// filesystem allows it; otherwise the target's content is copied, so the second
// name always exists with the same bytes (#911).
func (e *Extractor) createHardLink(root *os.Root, relPath string, header *tar.Header) error {
	targetPath := filepath.Join(e.config.OutputDir, header.Linkname) // #nosec G305 -- containment is verified immediately below
	if !strings.HasPrefix(targetPath, filepath.Clean(e.config.OutputDir)+string(os.PathSeparator)) {
		return fmt.Errorf("invalid hard link target: %s (possible path traversal)", header.Linkname)
	}
	targetRel, err := e.relOutputPath(targetPath)
	if err != nil {
		return err
	}
	fi, err := root.Lstat(targetRel)
	if err != nil {
		return fmt.Errorf("hard link %s: target %s was not extracted: %w", header.Name, header.Linkname, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("hard link %s: target %s is not a regular file", header.Name, header.Linkname)
	}
	if !e.config.OverwriteExisting {
		if _, err := root.Lstat(relPath); err == nil {
			e.stats.SkippedFiles++
			return nil
		}
	}
	if err := mkdirParentsContained(root, relPath); err != nil {
		return err
	}
	if lfi, err := root.Lstat(relPath); err == nil {
		if lfi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to extract %s: destination path is a symlink", relPath)
		}
		if err := root.Remove(relPath); err != nil {
			return fmt.Errorf("replace %s: %w", relPath, err)
		}
	}

	if err := root.Link(targetRel, relPath); err != nil {
		if err := copyContained(root, targetRel, relPath, fi.Mode().Perm()); err != nil {
			return fmt.Errorf("hard link %s: %w", header.Name, err)
		}
	}
	e.stats.HardLinksExtracted++
	e.stats.FilesExtracted++
	e.stats.BytesExtracted += fi.Size()
	return nil
}

// copyContained copies the file src to dst, both inside root.
func copyContained(root *os.Root, src, dst string, perm os.FileMode) error {
	in, err := root.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := root.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
