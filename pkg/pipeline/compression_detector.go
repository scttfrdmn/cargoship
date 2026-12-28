package pipeline

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"
)

// probeMinSize is the file size at or above which an unknown-extension file that
// passed the extension/magic checks is sampled with a real compression probe
// (#511). Small files don't create the giant frames the probe guards against.
const probeMinSize = 8 << 20 // 8 MiB

// CompressionDetector determines if a file is already compressed
type CompressionDetector struct {
	// Configuration
	skipExtensions   map[string]bool
	knownExtensions  map[string]bool // extensions whose magic bytes aren't read (shouldCheckMagicBytes)
	skipMagicBytes   []magicBytePattern
	entropyThreshold float64

	// Issue #34 Phase 3.3: Cache for compression decisions to avoid re-analyzing same extensions
	// Maps extension (e.g., ".txt") to compression decision (shouldCompress, reason):
	// one made from the extension alone, or the majority of its first
	// sampledPerExtension files' (#2812).
	decisionCache sync.Map // map[string]*compressionDecision

	// samples holds, by extension, the verdicts of the files of it judged on
	// their content so far, until sampledPerExtension are (#2812); an
	// incompressible probe verdict isn't one.
	samples sync.Map // map[string]*extensionSample

	// unprobed holds each extension a file of which was judged compressible
	// with its magic bytes read, which identified no format: a later file of
	// it isn't probed (#511), as v0.54.0 cached that whole decision by the
	// extension. Its magic bytes are read still (#2812).
	unprobed sync.Map // map[string]struct{}
}

// sampledPerExtension is how many files of an extension whose magic bytes
// are read ShouldCompress judges on their content before their majority
// decides the rest of that extension (#2812 review, round 1): each read
// opened every such file, and made the archive of 5000 small files 80-96%
// slower than v0.54.0's, which judged the first alone.
const sampledPerExtension = 8

// extensionSample counts the verdicts of the files of an extension judged
// on their content, safe for concurrent use.
type extensionSample struct {
	mu                   sync.Mutex
	judged, compressible int
}

// add counts one more file judged, compressible or not, and returns the
// extension's verdict once sampledPerExtension are: their majority, a tie
// compressible (zstd over compressed data costs CPU; compressible data
// stored raw costs money). It is nil before then, and after, for the files
// judged concurrently with the last of them.
func (e *extensionSample) add(compressible bool) *compressionDecision {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.judged == sampledPerExtension {
		return nil
	}
	e.judged++
	if compressible {
		e.compressible++
	}
	if e.judged < sampledPerExtension {
		return nil
	}
	if 2*e.compressible >= e.judged {
		return &compressionDecision{shouldCompress: true, reason: "sampled_majority:compressible"}
	}
	return &compressionDecision{shouldCompress: false, reason: "sampled_majority:already_compressed"}
}

// magicBytePattern represents a magic byte signature
type magicBytePattern struct {
	offset int
	bytes  []byte
	desc   string
}

// compressionDecision caches the result of a compression check
// Issue #34 Phase 3.3: Avoids re-analyzing files with same extension
type compressionDecision struct {
	shouldCompress bool
	reason         string
}

// NewCompressionDetector creates a new compression detector
func NewCompressionDetector() *CompressionDetector {
	return &CompressionDetector{
		skipExtensions:   buildSkipExtensionsMap(),
		knownExtensions:  buildKnownExtensionsMap(),
		skipMagicBytes:   buildSkipMagicBytes(),
		entropyThreshold: 0.85, // High entropy suggests compressed/encrypted data
	}
}

// ShouldCompress returns true if the file should be compressed
// Issue #34 Phase 3.3: Now uses cache to avoid re-analyzing files with same extension
//
// #2812: each of an extension's first sampledPerExtension (8) files whose
// magic bytes are read (.dat, .bin, .tmp, or an extension it doesn't know)
// is judged on its content, then their majority decides the rest of that
// extension, which aren't opened; a tie is compressible. The first file
// alone decided before: the first .dat whose header was a GZIP signature
// turned compression off for every .dat after it, and a plain one turned it
// on for gzipped ones. An extension whose files differ after its first 8
// takes their majority: that residual bounds the cost to 8 opens an
// extension a detector. A file with no extension is judged on its content
// each time, as before. A decision made from the extension alone is cached
// by it at once.
//
// Of the 8, a verdict from magic bytes counts, and a compressible one, the
// #511 probe run or not; an incompressible probe verdict is the file's alone,
// counts toward none, and isn't cached (#511), so the next file of the
// extension is judged as v0.54.0 judged it. The probe is cached as v0.54.0
// cached it: once a file of an extension, its magic bytes identifying no
// format, is judged compressible, no later file of it is probed (unprobed).
// A large incompressible file after such a one is judged compressible, as
// in v0.54.0, a residual outside #2812.
//
// #1711 review: open opens the file when its content is to be read, once: the
// archiver's opens it through openContainedSourceFile, as the archive does.
// ShouldCompress opened path itself, by name, following links and blocking
// on a FIFO, and read up to 1 MiB of whatever the name held, an excluded file
// included. A file open can't open is judged compressible, and, since it
// shows nothing of its content, decides nothing for its extension (#2957).
func (d *CompressionDetector) ShouldCompress(path string, open func() (*os.File, error)) (bool, string) {
	ext := strings.ToLower(filepath.Ext(path))

	// Issue #34 Phase 3.3: Check cache first (80-95% hit rate expected)
	if ext != "" {
		if cached, ok := d.decisionCache.Load(ext); ok {
			decision := cached.(*compressionDecision)
			return decision.shouldCompress, decision.reason
		}
	}

	// Cache miss - compute decision
	var shouldCompress bool
	var reason string
	read := false      // the file's magic bytes were read: the decision is that file's, not its extension's
	probedOut := false // the #511 probe found it incompressible: that verdict is the file's alone

	// Check file extension against known compressed formats
	if ext != "" && d.skipExtensions[ext] {
		shouldCompress = false
		reason = "already_compressed_extension:" + ext
	} else if d.shouldCheckMagicBytes(ext) {
		f, err := open()
		if err != nil {
			// #2957: a file that can't be opened shows nothing of its
			// content, so it decides nothing for its extension: it counts
			// toward no sample and turns no probe off (unprobed), as an
			// incompressible probe verdict doesn't. It set both, and every
			// later large incompressible file of the extension was framed.
			return true, "compressible"
		}
		defer func() { _ = f.Close() }()
		read = true
		_, unprobed := d.unprobed.Load(ext)
		// For ambiguous files, check magic bytes
		if compressed, desc := d.checkMagicBytes(f); compressed {
			shouldCompress = false
			reason = "already_compressed_magic:" + desc
		} else if !unprobed && isLargeFile(f) && !d.probeCompressible(f) {
			// #511: a large unknown-extension file whose magic didn't match but that
			// barely compresses (e.g. an oddly-named already-compressed file) is
			// stored frameless, so a random reader never decodes a pointless frame.
			shouldCompress = false
			reason = "incompressible_probe"
			probedOut = true
		} else {
			shouldCompress = true
			reason = "compressible"
			if ext != "" && !unprobed {
				d.unprobed.Store(ext, struct{}{})
			}
		}
	} else {
		shouldCompress = true
		reason = "compressible"
	}

	// Store in cache for future lookups. A decision from the file's content
	// (magic bytes, probe) is content-specific, so it is NOT cached by
	// extension (#511, #2812); unprobed keeps what v0.54.0 kept of it, and
	// the majority of the extension's first files judged on their content
	// is cached once there are sampledPerExtension. An incompressible probe
	// verdict isn't one of them (the #2812 review, round 2): eight large
	// random files made already_compressed the verdict of every file of
	// their extension after them, plain logs included, stored raw unopened.
	if ext != "" && read && !probedOut {
		s, _ := d.samples.LoadOrStore(ext, &extensionSample{})
		if verdict := s.(*extensionSample).add(shouldCompress); verdict != nil {
			d.decisionCache.Store(ext, verdict)
		}
	}
	if ext != "" && !read {
		d.decisionCache.Store(ext, &compressionDecision{
			shouldCompress: shouldCompress,
			reason:         reason,
		})
	}

	return shouldCompress, reason
}

// isLargeFile reports whether f, nil if it couldn't be opened, is at least
// probeMinSize bytes.
func isLargeFile(f *os.File) bool {
	if f == nil {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Size() >= probeMinSize
}

// probeCompressible samples the first ~1 MiB of f and reports whether zstd
// shrinks it by at least 5%. A file that barely compresses is treated as already
// compressed (#511). On any read/encode error it defaults to true (compressible),
// preserving the prior behavior.
func (d *CompressionDetector) probeCompressible(f *os.File) bool {
	if f == nil {
		return true
	}
	sample := make([]byte, 1<<20)
	n, _ := io.ReadFull(io.NewSectionReader(f, 0, int64(len(sample))), sample)
	if n < 4096 { // too small to judge
		return true
	}
	sample = sample[:n]

	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest))
	if err != nil {
		return true
	}
	defer func() { _ = enc.Close() }()
	compressed := enc.EncodeAll(sample, nil)

	// Compressible only if it shrank by ≥5%.
	return len(compressed) < n*95/100
}

// checkMagicBytes reads the header of f, nil if it couldn't be opened (then
// assumed compressible, the safer default), and checks for compression
// signatures.
func (d *CompressionDetector) checkMagicBytes(f *os.File) (bool, string) {
	if f == nil {
		return false, ""
	}
	// Read first 512 bytes for magic byte detection
	header := make([]byte, 512)
	n, err := f.ReadAt(header, 0)
	if err != nil && err != io.EOF {
		return false, ""
	}
	header = header[:n]

	// Check all magic byte patterns
	for _, pattern := range d.skipMagicBytes {
		if pattern.offset+len(pattern.bytes) <= len(header) {
			if bytes.Equal(header[pattern.offset:pattern.offset+len(pattern.bytes)], pattern.bytes) {
				return true, pattern.desc
			}
		}
	}

	return false, ""
}

// shouldCheckMagicBytes determines if magic byte checking is worth the I/O
// cost for a file of ext, lower-cased.
// Issue #34 Phase 3.4: Expanded skip list to reduce unnecessary file opens (15-20% fewer checks)
func (d *CompressionDetector) shouldCheckMagicBytes(ext string) bool {
	// Check magic bytes for files without extension or unknown extensions
	if ext == "" || ext == ".dat" || ext == ".bin" || ext == ".tmp" {
		return true
	}
	return !d.knownExtensions[ext]
}

// buildKnownExtensionsMap creates the map of extensions with known
// compression status, whose magic bytes aren't read (15-20% reduction). It
// is built once a detector (#2812 review, round 1): built on each call, it
// cost about 5 µs a file once each file of an unknown extension was judged.
func buildKnownExtensionsMap() map[string]bool {
	return map[string]bool{
		// Text/code (definitely compressible)
		".txt": true, ".log": true, ".md": true, ".csv": true, ".tsv": true,
		".json": true, ".xml": true, ".yaml": true, ".yml": true, ".toml": true,
		".ini": true, ".conf": true, ".cfg": true, ".properties": true,

		// Source code
		".c": true, ".cpp": true, ".cc": true, ".cxx": true, ".h": true, ".hpp": true,
		".go": true, ".rs": true, ".java": true, ".kt": true, ".scala": true,
		".js": true, ".ts": true, ".jsx": true, ".tsx": true, ".vue": true,
		".py": true, ".rb": true, ".php": true, ".pl": true, ".r": true,
		".sh": true, ".bash": true, ".zsh": true, ".fish": true,
		".sql": true, ".html": true, ".htm": true, ".css": true, ".scss": true,
		".sass": true, ".less": true, ".swift": true, ".m": true, ".mm": true,

		// Images (already compressed)
		".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".webp": true,
		".bmp": true, ".ico": true, ".svg": true, ".tiff": true, ".tif": true,
		".heic": true, ".heif": true, ".avif": true, ".jp2": true, ".j2k": true,

		// Video (already compressed)
		".mp4": true, ".m4v": true, ".mov": true, ".avi": true, ".mkv": true,
		".webm": true, ".flv": true, ".wmv": true, ".mpg": true, ".mpeg": true,
		".3gp": true, ".mts": true, ".m2ts": true,

		// Audio (already compressed)
		".mp3": true, ".aac": true, ".m4a": true, ".ogg": true, ".oga": true,
		".opus": true, ".wma": true, ".flac": true, ".wav": true,

		// Archives (already compressed)
		".zip": true, ".gz": true, ".gzip": true, ".bz2": true, ".bzip2": true,
		".xz": true, ".7z": true, ".rar": true, ".tar": true,
		".tgz": true, ".tbz2": true, ".txz": true, ".zst": true, ".zstd": true,
		".lz4": true, ".lzma": true,

		// Documents (compressed or text-based)
		".pdf": true, ".docx": true, ".xlsx": true, ".pptx": true,
		".odt": true, ".ods": true, ".odp": true, ".epub": true,
		".doc": true, ".xls": true, ".ppt": true, ".rtf": true,

		// Executables/packages
		".apk": true, ".jar": true, ".war": true, ".ipa": true,
		".deb": true, ".rpm": true, ".dmg": true, ".pkg": true,
		".exe": true, ".dll": true, ".so": true, ".dylib": true,
	}
}

// buildSkipExtensionsMap creates a map of file extensions that are already compressed
func buildSkipExtensionsMap() map[string]bool {
	extensions := []string{
		// Image formats (compressed)
		".jpg", ".jpeg", ".jpe", ".jfif",
		".png", // Uses DEFLATE compression
		".gif",
		".webp",
		".heic", ".heif",
		".avif",
		".jp2", ".j2k", // JPEG 2000

		// Video formats (compressed)
		".mp4", ".m4v", ".m4a",
		".mov",
		".avi",
		".mkv",
		".webm",
		".flv",
		".wmv",
		".mpg", ".mpeg",
		".3gp",
		".ts", ".mts",

		// Audio formats (compressed)
		".mp3",
		".aac", ".m4a",
		".ogg", ".oga",
		".opus",
		".wma",
		".flac", // Lossless but compressed

		// Archives (already compressed)
		".zip",
		".gz", ".gzip",
		".bz2", ".bzip2",
		".xz",
		".7z",
		".rar",
		".tar.gz", ".tgz",
		".tar.bz2", ".tbz2",
		".tar.xz", ".txz",
		".zst", ".zstd",
		".lz4",
		".lzma",

		// Documents (may be compressed containers)
		".pdf",                    // Uses internal compression
		".docx", ".xlsx", ".pptx", // ZIP-based
		".odt", ".ods", ".odp", // ZIP-based
		".epub", // ZIP-based

		// Executables (may be compressed)
		".apk", // ZIP-based
		".jar", // ZIP-based
		".war", // ZIP-based
		".ipa", // ZIP-based

		// Genomics (already compressed): CRAM is its own container, BAM/BCF are
		// BGZF-wrapped. #511 — these were being framed pointlessly.
		".cram",
		".bam",
		".bcf",

		// Other compressed formats
		".dmg",  // macOS disk images
		".iso",  // May contain compressed files
		".vmdk", // Virtual machine disks (often compressed)
		".vhd", ".vhdx",
		".qcow2",
	}

	m := make(map[string]bool, len(extensions))
	for _, ext := range extensions {
		m[ext] = true
	}
	return m
}

// buildSkipMagicBytes creates a list of magic byte patterns for compressed formats
func buildSkipMagicBytes() []magicBytePattern {
	return []magicBytePattern{
		// Archives
		{0, []byte{0x50, 0x4B, 0x03, 0x04}, "ZIP"},
		{0, []byte{0x50, 0x4B, 0x05, 0x06}, "ZIP_empty"},
		{0, []byte{0x50, 0x4B, 0x07, 0x08}, "ZIP_spanned"},
		{0, []byte{0x1F, 0x8B}, "GZIP"},
		{0, []byte{0x42, 0x5A, 0x68}, "BZIP2"},
		{0, []byte{0xFD, 0x37, 0x7A, 0x58, 0x5A, 0x00}, "XZ"},
		{0, []byte{0x37, 0x7A, 0xBC, 0xAF, 0x27, 0x1C}, "7Z"},
		{0, []byte{0x52, 0x61, 0x72, 0x21, 0x1A, 0x07}, "RAR"},
		{0, []byte{0x28, 0xB5, 0x2F, 0xFD}, "ZSTD"},
		{0, []byte{0x04, 0x22, 0x4D, 0x18}, "LZ4"},
		{0, []byte{0x43, 0x52, 0x41, 0x4D}, "CRAM"}, // #511: CRAM is not gzip-wrapped, so an extension miss slips past the gzip magic

		// Images
		{0, []byte{0xFF, 0xD8, 0xFF}, "JPEG"},
		{0, []byte{0x89, 0x50, 0x4E, 0x47}, "PNG"},
		{0, []byte{0x47, 0x49, 0x46, 0x38}, "GIF"},
		{0, []byte{0x52, 0x49, 0x46, 0x46}, "WEBP"}, // RIFF container
		{4, []byte{0x66, 0x74, 0x79, 0x70, 0x68, 0x65, 0x69, 0x63}, "HEIC"},

		// Video
		{4, []byte{0x66, 0x74, 0x79, 0x70}, "MP4"},
		{0, []byte{0x00, 0x00, 0x00, 0x18, 0x66, 0x74, 0x79, 0x70}, "MP4_alt"},
		{0, []byte{0x1A, 0x45, 0xDF, 0xA3}, "WEBM/MKV"},
		{0, []byte{0x46, 0x4C, 0x56}, "FLV"},

		// Audio
		{0, []byte{0xFF, 0xFB}, "MP3"},
		{0, []byte{0xFF, 0xF3}, "MP3_alt"},
		{0, []byte{0xFF, 0xF2}, "MP3_alt2"},
		{0, []byte{0x49, 0x44, 0x33}, "MP3_ID3"},
		{0, []byte{0x4F, 0x67, 0x67, 0x53}, "OGG"},
		{0, []byte{0x66, 0x4C, 0x61, 0x43}, "FLAC"},

		// Documents
		{0, []byte{0x25, 0x50, 0x44, 0x46}, "PDF"},

		// Executables
		{0, []byte{0x4D, 0x5A}, "PE/EXE"},
		{0, []byte{0x7F, 0x45, 0x4C, 0x46}, "ELF"},
	}
}
