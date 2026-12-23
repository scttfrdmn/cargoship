// Package extraction provides streaming decompression and extraction from S3 archives
package extraction

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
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

// ErrMaxBytes is what an extraction fails with when it would write more
// than ExtractorConfig.MaxBytes (#2736).
var ErrMaxBytes = errors.New("the extraction's byte limit")

// ErrMaxEntries is what an extraction fails with when it would create more
// entries than ExtractorConfig.MaxEntries (#2743).
var ErrMaxEntries = errors.New("the extraction's entry limit")

// ErrDecodeLimit is what an extraction fails with when its tar stream
// decodes to more than the decode limit MaxBytes sets (#2744 review).
var ErrDecodeLimit = errors.New("the extraction's decode limit")

// The decode limit is MaxBytes, plus entryAllowance for each file, hard
// link and symlink the extraction extracts, plus the bytes of the files
// they replace up to MaxBytes in all, plus decodeFloor. An entry's
// tar overhead is its 512-byte header, the PAX or GNU long-name headers
// ahead of it (GNU tar's posix format writes one for every file), and up to
// 511 bytes of padding: about 2 KiB at most. 4 KiB is also the block such
// an entry takes on most filesystems. decodeFloor covers the end of the
// archive and its directories' headers.
const (
	entryAllowance = 4 << 10
	decodeFloor    = 1 << 20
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

	// MaxBytes, if above 0, is the most bytes the extraction may write
	// (#2736): each regular file's size, a sparse file's holes included, each
	// symlink's target, and the copy of a hard link the filesystem can't
	// make, less what each file, hard link or symlink of the extraction's own
	// that a later entry replaces was counted (a regular file or hard link
	// only where no other hard link names its file, and on Windows, whose
	// link counts aren't read, never: there, each copy of a file an appended
	// tar holds counts). One already in OutputDir, with OverwriteExisting,
	// gives back nothing, as the extraction counted nothing for it, and so
	// does one past the first 1,048,576 entries it extracts (#2757 review,
	// round 4), or past the first 64 MiB of their paths (round 5). With
	// BlockSize set, it counts them
	// in blocks (#2743). An extraction that would write more fails with
	// ErrMaxBytes before it does. MaxBytes also sets a decode limit on the
	// whole tar stream (headers, members, and the entries it skips or can't
	// extract): MaxBytes, plus 4 KiB for each file, hard link and symlink it
	// extracts, plus the bytes of its own regular files they replaced, at
	// most MaxBytes in all, plus 1 MiB. So it is never more than twice
	// MaxBytes, plus 4 KiB an entry and 1 MiB, however often an archive
	// rewrites a file. An extraction that decodes more fails with
	// ErrDecodeLimit. The write limit's credit has no cap. 0 is
	// no limit. An archive's compressed size says nothing of what it decodes
	// to: a few KiB of zstd can decode to GiBs.
	MaxBytes int64

	// BlockSize, if above 0, is the block a filesystem stores a file in, and
	// MaxBytes counts what an entry takes on disk in those blocks (#2743): a
	// regular file's size, a symlink's target and a hard link's copy each
	// rounded up to whole blocks, so a 1-byte file counts a block and an
	// empty one none, and a symlink with a target a block, a short target
	// too, which many filesystems keep in the inode instead (#2757 review,
	// round 4), and a block for each directory the extraction
	// creates. With MaxEntries 0, or EntryBlocks, every entry it creates
	// counts at least a block, an empty file and a hard link it makes too,
	// since nothing else bounds them (#2757 review), and a hard link it
	// makes always does, which creates no inode for MaxEntries to count
	// (#2785). Bytes alone undercount an archive of very many tiny files by
	// up to the block size over each. A filesystem that
	// stores a tiny file in less, inline, takes less than MaxBytes counts.
	// 0 counts bytes, and directories as none.
	BlockSize int64

	// EntryBlock, if above 0 and below BlockSize, is the block MaxBytes
	// counts what isn't a regular file's content in, in place of BlockSize
	// (#2838 review, 2): the block an entry counts at least, with
	// MaxEntries 0 or EntryBlocks, an empty file and a hard link it makes
	// among them, a symlink's target, and a directory. A filesystem with
	// large blocks, such as XFS, btrfs or tmpfs with 64 KiB ones, takes no
	// block for an empty file, and mostly keeps a directory or a symlink
	// in its inode or in less than one of those: counted a whole one each,
	// an archive of many empty entries was refused that fits. 0 is
	// BlockSize.
	EntryBlock int64

	// MaxEntries, if above 0, is the most inodes the extraction may create
	// in OutputDir (#2743): one for each regular file, directory and symlink
	// at a path that held nothing, and for each hard link the filesystem
	// can't make, which it copies. A hard link it makes, and an entry that
	// replaces another, create none, unless what it replaces is a regular
	// file another hard link still names (on Windows, whose link counts
	// aren't read, never). With BlockSize set, a hard link it makes counts a
	// block against MaxBytes instead (#2785). A filesystem has a fixed
	// number of inodes, which an archive of very many empty entries uses up
	// inside any byte limit.
	// An extraction that would create more fails with ErrMaxEntries before
	// it does. 0 is no limit.
	MaxEntries int64

	// EntryBlocks, with BlockSize set, has every entry the extraction
	// creates count at least a block, as with MaxEntries 0, where MaxEntries
	// bounds the entries too: for a filesystem whose inodes aren't known to
	// be a fixed table, so neither limit alone bounds what its entries take
	// (#2757 review, round 3).
	EntryBlocks bool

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
	written   int64             // the bytes the extraction has written, or is about to (#2736)
	decode    *decodeLimit      // the tar stream's decode limit, nil for none
	extracted int               // the files, hard links and symlinks it has extracted
	replaced  int64             // the bytes of the regular files its entries replaced
	created   int64             // the inodes it has created, or is about to (#2743)
	charges   map[string]charge // what it counted for each entry it extracted, by its path (credit)

	// chargeKeys is the bytes of the paths charges records, and
	// chargeKeyCap the most it may: maxChargeKeyBytes, which a test lowers.
	chargeKeys, chargeKeyCap int64

	// link makes a hard link inside root; nil is (*os.Root).Link. A test
	// sets one that fails, as a filesystem without hard links does.
	link func(root *os.Root, oldname, newname string) error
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
	if config.MaxBytes < 0 {
		return nil, fmt.Errorf("MaxBytes cannot be negative: %d", config.MaxBytes)
	}
	if config.BlockSize < 0 {
		return nil, fmt.Errorf("BlockSize cannot be negative: %d", config.BlockSize)
	}
	if config.EntryBlock < 0 {
		return nil, fmt.Errorf("EntryBlock cannot be negative: %d", config.EntryBlock)
	}
	if config.MaxEntries < 0 {
		return nil, fmt.Errorf("MaxEntries cannot be negative: %d", config.MaxEntries)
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
		config:       config,
		chargeKeyCap: maxChargeKeyBytes,
	}, nil
}

// Extract performs streaming extraction from S3 to local filesystem
func (e *Extractor) Extract(ctx context.Context) (*ExtractionStats, error) {
	e.startTime = time.Now()
	e.written, e.decode, e.extracted, e.replaced, e.created, e.charges, e.chargeKeys = 0, nil, 0, 0, 0, nil, 0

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

	// #2736: no manifest records what a migrated archive decodes to, so the
	// caller's limit bounds it, the whole tar stream counted.
	var in io.Reader = reader
	if e.config.MaxBytes > 0 {
		e.decode = &decodeLimit{r: reader, limit: e.config.MaxBytes + decodeFloor, e: e}
		in = e.decode
	}

	// Create tar reader
	tarReader := tar.NewReader(in)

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

// decodeLimit reads r, and fails with ErrDecodeLimit once r has more than
// limit bytes to give (#2736). The limit grows as e extracts entries.
type decodeLimit struct {
	r     io.Reader
	read  int64
	limit int64
	e     *Extractor
}

// Read implements io.Reader.
func (d *decodeLimit) Read(p []byte) (int, error) {
	if d.read >= d.limit {
		// Any byte more is one past the limit.
		var one [1]byte
		n, err := d.r.Read(one[:])
		if n > 0 {
			return 0, d.e.pastDecodeLimit(d.limit)
		}
		return 0, err
	}
	if int64(len(p)) > d.limit-d.read {
		p = p[:d.limit-d.read]
	}
	n, err := d.r.Read(p)
	d.read += int64(n)
	return n, err
}

// archive is the archive e extracts, quoted for an error.
func (e *Extractor) archive() string {
	return fmt.Sprintf("%q", "s3://"+e.config.Bucket+"/"+e.config.Key)
}

// pastDecodeLimit is the error of a tar stream that decodes past limit.
func (e *Extractor) pastDecodeLimit(limit int64) error {
	return fmt.Errorf("%s decodes to more than %d bytes, %w: the byte limit (%d), plus 4 KiB for each file, "+
		"hard link and symlink it extracted (%d so far), plus the bytes of the files they replaced (%d so far), "+
		"which count for at most the byte limit, plus 1 MiB; the rest of the stream is headers, entries it skips "+
		"or can't extract, and files it rewrote past that", e.archive(), limit, ErrDecodeLimit, e.config.MaxBytes,
		e.extracted, e.replaced)
}

// spend counts the n bytes the extraction is about to write for the entry
// name. It fails, so they aren't written, when they would take it past
// MaxBytes (#2736).
func (e *Extractor) spend(n int64, name string) error {
	return e.spendCost(e.cost(n), name)
}

// spendCost is spend of an entry that costs n, as cost or linkCost counts
// it.
func (e *Extractor) spendCost(n int64, name string) error {
	if e.config.MaxBytes <= 0 {
		return nil
	}
	if n > e.config.MaxBytes-e.written {
		var in string
		if e.config.BlockSize > 0 {
			in = fmt.Sprintf(" in %d-byte blocks", e.config.BlockSize)
		}
		return fmt.Errorf("%s would write more than %d bytes%s, %w: %q adds %d", e.archive(), e.config.MaxBytes,
			in, ErrMaxBytes, name, n)
	}
	e.written += n
	return nil
}

// cost is what MaxBytes counts for an entry the extraction creates with n
// bytes of content: its blocks (blocksOf), and with BlockSize set and no
// MaxEntries, or EntryBlocks, at least one (#2757 review). A filesystem with
// no fixed number of inodes, which migrate sets no MaxEntries for, takes
// room for every entry, an empty file and a hard link too, and without the
// block an archive of millions of empty entries extracted unbounded.
//
// #2838 review, 2: n is a regular file's content, which counts in
// BlockSize, and the block at least is entryBlock's.
func (e *Extractor) cost(n int64) int64 {
	return e.floored(blocksOf(n, e.config.BlockSize))
}

// hardLinkCost is what MaxBytes counts for a hard link the extraction
// makes, with BlockSize set: an entryBlock, its directory entry's share of
// a block (#2785). Nothing else bounds the links: one creates no inode, so
// MaxEntries doesn't count it, and it writes no content. A link counted a
// block only where no MaxEntries bounds the entries, or with EntryBlocks
// (cost), so on a filesystem with a fixed inode table (ext2, ext3, ext4),
// where migrate sets MaxEntries, an archive of a file and millions of links
// to it, a few KiB of zstd, made directory entries until they filled the
// disk. 0 without BlockSize, which counts bytes.
func (e *Extractor) hardLinkCost() int64 {
	if e.config.BlockSize <= 0 {
		return 0
	}
	return e.entryBlock()
}

// linkCost is what MaxBytes counts for a symlink whose target is n bytes:
// its blocks of entryBlock, and the floor cost has (#2838 review, 2).
func (e *Extractor) linkCost(n int64) int64 {
	return e.floored(blocksOf(n, e.entryBlock()))
}

// floored is c, at least entryBlock with BlockSize set and no MaxEntries,
// or EntryBlocks (cost).
func (e *Extractor) floored(c int64) int64 {
	if e.config.BlockSize > 0 && (e.config.MaxEntries <= 0 || e.config.EntryBlocks) {
		c = max(c, e.entryBlock())
	}
	return c
}

// entryBlock is the block what isn't a regular file's content counts in:
// EntryBlock, where it is set and below BlockSize, and BlockSize
// otherwise (#2838 review, 2).
func (e *Extractor) entryBlock() int64 {
	if b := e.config.EntryBlock; b > 0 && b < e.config.BlockSize {
		return b
	}
	return e.config.BlockSize
}

// blocksOf is n bytes of an entry's content as MaxBytes counts them: in
// whole blocks of b, with b set (#2743).
func blocksOf(n, b int64) int64 {
	switch {
	case b <= 0:
		return n
	case n <= 0:
		return 0
	case (n-1)/b >= math.MaxInt64/b:
		return math.MaxInt64
	}
	return ((n-1)/b + 1) * b
}

// unspend takes back c, what spendCost counted for an entry the extraction
// didn't create after all (#2757 review).
func (e *Extractor) unspend(c int64) {
	if e.config.MaxBytes > 0 {
		e.written -= c
	}
}

// newEntry counts an inode the extraction is about to create for the
// entry name. It fails, so the inode isn't created, when it would take
// the extraction past MaxEntries (#2743).
func (e *Extractor) newEntry(name string) error {
	if e.config.MaxEntries <= 0 {
		return nil
	}
	if e.created >= e.config.MaxEntries {
		return fmt.Errorf("%s would create more than %d entries, %w: %q is one more", e.archive(),
			e.config.MaxEntries, ErrMaxEntries, name)
	}
	e.created++
	return nil
}

// newDir counts the directory dir the extraction is about to create: an
// inode, and with BlockSize set, a block (#2743), of entryBlock (#2838
// review, 2).
func (e *Extractor) newDir(dir string) error {
	if err := e.newEntry(dir + "/"); err != nil {
		return err
	}
	if e.config.BlockSize <= 0 {
		return nil
	}
	return e.spendCost(e.entryBlock(), dir+"/")
}

// newInode reports whether an entry at a path where Lstat found fi, or
// failed with err, creates an inode: when nothing was there, or a regular
// file another hard link names, whose inode stays (#2743).
func newInode(fi os.FileInfo, err error) bool {
	return err != nil || (fi.Mode().IsRegular() && otherLinks(fi))
}

// charge is what the extraction counted for an entry it extracted (#2757
// review, round 4): cost, to the write limit, and bytes, of a regular file
// the bytes it decoded, which the decode limit gives back when a later entry
// replaces it.
type charge struct{ cost, bytes int64 }

// maxCharges and maxChargeKeyBytes bound what an extraction remembers of
// its entries' charges: 1,048,576 of them, keyed by paths of 64 MiB in all.
// One past either gives back nothing when a later entry replaces it, which
// errs toward refusing an archive, never toward writing past MaxBytes. Each
// key is a copy of its path, so it holds no more than the path, and the
// record takes about 150 MiB at most: the paths, and up to 80 MiB of the
// map's slots. #2757 review,
// round 5: bounded by count alone, by paths of up to 4 KiB, it could grow
// to about 4 GiB.
const (
	maxCharges        = 1 << 20
	maxChargeKeyBytes = 64 << 20
)

// charged records what spend counted for the entry at path, of n bytes of
// content, bytes of them decoded from the stream, so that credit gives
// back that and no more. Only an extraction that may replace an entry,
// with OverwriteExisting, and has a limit, records them.
func (e *Extractor) charged(path string, n, bytes int64) {
	e.chargedCost(path, e.cost(n), bytes)
}

// chargedCost is charged of an entry that cost n, as cost or linkCost
// counts it.
func (e *Extractor) chargedCost(path string, n, bytes int64) {
	if e.config.MaxBytes <= 0 || !e.config.OverwriteExisting {
		return
	}
	if e.charges == nil {
		e.charges = map[string]charge{}
	}
	c := charge{cost: n, bytes: bytes}
	if _, ok := e.charges[path]; ok {
		e.charges[path] = c
		return
	}
	if len(e.charges) >= maxCharges || int64(len(path)) > e.chargeKeyCap-e.chargeKeys {
		return
	}
	e.charges[strings.Clone(path)] = c
	e.chargeKeys += int64(len(path))
}

// credit gives back, when an entry replaces the one at path, what the
// extraction counted for that one (charged), and forgets it: to the write
// limit, where freed, as the entry there was the last name of its file,
// and to the decode limit, as many more bytes as it decoded for it, since
// the entry's bytes decode again (#2744 review), up to MaxBytes in all. A
// symlink's target is in its header, which the decode limit allows for.
// #2757 review, round 4: it gave back what the entry there would cost, so
// one already in OutputDir, which the extraction never counted, gave back
// its blocks, and a hard link, counted cost(0), its file's: an archive that
// replaced them wrote past MaxBytes. Gone with the last name of its file,
// what is left of a file another link names is that link's: one whose own
// charge is a link's (hardLinkCost) gives back no more than that, which errs
// low.
func (e *Extractor) credit(path string, freed bool) {
	c, ok := e.charges[path]
	if !ok {
		return
	}
	delete(e.charges, path)
	e.chargeKeys -= int64(len(path))
	if !freed || e.config.MaxBytes <= 0 {
		return
	}
	e.written -= c.cost
	if c.bytes <= 0 {
		return
	}
	before := min(e.replaced, e.config.MaxBytes)
	e.replaced += c.bytes
	if e.decode != nil {
		// #2744 review, round 2: the decode limit's credit is at most
		// MaxBytes in all. Uncapped, an archive that rewrites one name over
		// and over passed both limits, and decoded for as long as it liked.
		e.decode.limit += min(e.replaced, e.config.MaxBytes) - before
	}
}

// extractedEntry counts a file, hard link or symlink the extraction
// extracts, and allows its tar overhead in the decode limit (#2744 review).
func (e *Extractor) extractedEntry() {
	e.extracted++
	if e.decode != nil {
		e.decode.limit += entryAllowance
	}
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
		e.extractedEntry()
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

// mkdirParents creates the parent directories of relPath inside root, each
// counted for the extraction's limits (#2743).
func (e *Extractor) mkdirParents(root *os.Root, relPath string) error {
	return mkdirContained(root, path.Dir(relPath), 0755, e.newDir)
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
//
// made, if not nil, is called with each directory before it is created,
// and an error it returns stops the walk before it is (#2743).
func mkdirContained(root *os.Root, dir string, perm os.FileMode, made func(dir string) error) error {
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
		if made != nil {
			if err := made(cur); err != nil {
				return err
			}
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
	if err := mkdirContained(root, relPath, mode.Perm(), e.newDir); err != nil {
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
	if err := e.mkdirParents(root, relPath); err != nil {
		return err
	}

	// Refuse to write through a symlink at the leaf. root already blocks a link
	// pointing outside OutputDir; this also rejects one pointing back inside it,
	// because an extraction should write the path the archive named rather than
	// wherever a link happens to lead. (#341)
	existing, err := root.Lstat(relPath)
	if err == nil && existing.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to extract %s: destination path is a symlink", relPath)
	}
	// #2749: an entry replaces what is at its path, as GNU tar and bsdtar do,
	// rather than writing into it. Create truncated the inode there, which a
	// hard link an earlier entry made shares with another name, so a later
	// entry rewrote that file too.
	if err == nil && !existing.IsDir() {
		if err := root.Remove(relPath); err != nil {
			return fmt.Errorf("replace %s: %w", relPath, err)
		}
		// #2750 review: removing a file frees its bytes only where no other
		// link names it, as for a hard link (createHardLink). Credited as
		// truncating it freed them, an entry over a file another link kept
		// wrote past MaxBytes.
		e.credit(relPath, soleLink(existing))
	}
	// #2743: the file it creates is a new inode where nothing was there, and
	// where it replaced a file another hard link names, whose inode stays
	// with that link (newInode). #2757 review: since #2749 an entry no
	// longer truncates the file in place, so that one counts too.
	fresh := newInode(existing, err)

	// #2736: a sparse file's size counts its holes, which a filesystem
	// without sparse files writes.
	if err := e.spend(header.Size, header.Name); err != nil {
		return err
	}
	e.charged(relPath, header.Size, header.Size)
	if fresh {
		if err := e.newEntry(header.Name); err != nil {
			return err
		}
	}
	e.extractedEntry()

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
	if err := e.mkdirParents(root, relPath); err != nil {
		return err
	}

	// Remove existing symlink if overwrite is enabled
	existing, lerr := root.Lstat(relPath)
	if e.config.OverwriteExisting && lerr == nil && root.Remove(relPath) == nil {
		// #2743: a symlink removed frees what it took, and a file only
		// where no other link names it.
		e.credit(relPath, existing.Mode()&os.ModeSymlink != 0 || soleLink(existing))
	}

	// #2743: a symlink counts its target, rounded up to a block, a short
	// one too. ext4, XFS and others keep a short target in the inode, so
	// that overcounts, and errs safe (#2757 review, round 4). #2838 review,
	// 2: a block of entryBlock, not the unit a file's content counts in.
	cost := e.linkCost(int64(len(header.Linkname)))
	if err := e.spendCost(cost, header.Name); err != nil {
		return err
	}
	e.chargedCost(relPath, cost, 0)
	if newInode(existing, lerr) {
		if err := e.newEntry(header.Name); err != nil {
			return err
		}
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
	if err := e.mkdirParents(root, relPath); err != nil {
		return err
	}
	lfi, lerr := root.Lstat(relPath)
	if lerr == nil {
		if lfi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to extract %s: destination path is a symlink", relPath)
		}
		if err := root.Remove(relPath); err != nil {
			return fmt.Errorf("replace %s: %w", relPath, err)
		}
		// #2744 review: removing a file frees its bytes only where no other
		// link names it.
		e.credit(relPath, soleLink(lfi))
	}

	link := e.link
	if link == nil {
		link = (*os.Root).Link
	}
	// #2757 review: a hard link takes no block, but counts one (hardLinkCost)
	// before it is made.
	lc := e.hardLinkCost()
	if err := e.spendCost(lc, header.Name); err != nil {
		return err
	}
	e.chargedCost(relPath, lc, 0)
	if err := link(root, targetRel, relPath); err != nil {
		// #2736: a copy writes the target's bytes again, which count in
		// place of the link's.
		e.unspend(lc)
		if err := e.spend(fi.Size(), header.Name); err != nil {
			return err
		}
		e.charged(relPath, fi.Size(), 0)
		// #2743: and is an inode of its own.
		if newInode(lfi, lerr) {
			if err := e.newEntry(header.Name); err != nil {
				return err
			}
		}
		if err := copyContained(root, targetRel, relPath, fi.Mode().Perm()); err != nil {
			return fmt.Errorf("hard link %s: %w", header.Name, err)
		}
	}
	e.stats.HardLinksExtracted++
	e.stats.FilesExtracted++
	e.extractedEntry()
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
