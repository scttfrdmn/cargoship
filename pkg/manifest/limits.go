package manifest

import (
	"errors"
	"fmt"
	"io"
)

// Safety limits bound the memory a single manifest or object read may allocate,
// so a hostile or corrupt archive/manifest cannot force an unbounded allocation
// (CWE-400/409, CSH-SEC-003). They are deliberately generous — far above any
// real workload — but finite.
const (
	// MaxManifestObjectBytes bounds a manifest object as stored in S3 (gzip on
	// the wire). Manifests are JSON metadata; even millions of files stay well
	// under this.
	MaxManifestObjectBytes = 512 << 20 // 512 MiB

	// MaxManifestJSONBytes bounds the manifest JSON after gzip decompression, so
	// a small hostile object cannot decompress into an unbounded allocation
	// (a gzip bomb).
	MaxManifestJSONBytes = 4 << 30 // 4 GiB

	// MaxObjectBytes is the finite fallback cap for a chunk/object read whose
	// expected size the manifest does not declare. When the manifest DOES declare
	// a size, the read is bounded to that (plus a small slack) instead.
	MaxObjectBytes = 8 << 30 // 8 GiB

	// objectSizeSlack is allowed over the manifest's declared object size before
	// a read is rejected, absorbing benign framing/padding differences.
	objectSizeSlack = 1 << 20 // 1 MiB

	// MaxManifestFiles and MaxManifestChunks bound the entry counts a manifest
	// may carry — generous but finite, so a crafted manifest cannot describe an
	// impossibly large dataset that exhausts memory downstream.
	MaxManifestFiles  = 100_000_000
	MaxManifestChunks = 10_000_000
)

// readAllLimited reads all of r but no more than max bytes, returning an
// "exceeds safety limit" error if the source holds more. It reads max+1 through
// an io.LimitReader so an over-limit source is detected, not silently truncated
// (CSH-SEC-003). what names the source in the error.
func readAllLimited(r io.Reader, max int64, what string) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("%s exceeds safety limit of %d bytes (CSH-SEC-003)", what, max)
	}
	return data, nil
}

// limitedBody is readAllLimited for a body that is consumed as it streams
// rather than read into memory (#1034). Restore (#1143) and deep verify (#1159)
// both read chunk objects through it (#1163). A read that would take it past
// max bytes fails with the same "exceeds safety limit" error (CSH-SEC-003), and
// keeps failing, where io.LimitReader would end the stream with a clean EOF and
// let an oversized object pass as a short one. With short set, an end of body
// before min bytes fails with short's error, so a consumer never sees a clean
// EOF from a truncated object either.
type limitedBody struct {
	r     io.Reader
	n     int64 // bytes read so far
	max   int64
	min   int64
	what  string
	short func(got int64) error
}

// Read implements io.Reader.
func (b *limitedBody) Read(p []byte) (int, error) {
	if b.n > b.max {
		return 0, b.exceeded()
	}
	if room := b.max + 1 - b.n; int64(len(p)) > room {
		p = p[:room]
	}
	n, err := b.r.Read(p)
	b.n += int64(n)
	if b.n > b.max {
		return n, b.exceeded()
	}
	if err == io.EOF && b.n < b.min && b.short != nil {
		return n, b.short(b.n)
	}
	return n, err
}

func (b *limitedBody) exceeded() error {
	return fmt.Errorf("%s exceeds safety limit of %d bytes (CSH-SEC-003)", b.what, b.max)
}

// Close closes the body, when it is one that closes.
func (b *limitedBody) Close() error {
	if c, ok := b.r.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

// objectReadLimit returns the byte cap for reading an object whose manifest-
// declared size is expected (0 or negative = unknown → the finite MaxObjectBytes
// fallback). A small slack is added so benign padding doesn't trip the cap.
func objectReadLimit(expected int64) int64 {
	if expected <= 0 {
		return MaxObjectBytes
	}
	return expected + objectSizeSlack
}

// validateManifestCounts rejects a manifest whose declared entry counts exceed
// the finite safety limits, so nothing downstream allocates per-entry from an
// impossibly large dataset (CSH-SEC-003). Split out from FromJSON so the
// threshold logic is testable without allocating the entries.
func validateManifestCounts(files, chunks int) error {
	if files > MaxManifestFiles {
		return fmt.Errorf("manifest declares %d files, exceeds safety limit of %d (CSH-SEC-003)", files, MaxManifestFiles)
	}
	if chunks > MaxManifestChunks {
		return fmt.Errorf("manifest declares %d chunks, exceeds safety limit of %d (CSH-SEC-003)", chunks, MaxManifestChunks)
	}
	return nil
}

// checkContentLength rejects an S3 object whose reported ContentLength already
// exceeds limit, before any bytes are read (CSH-SEC-003). A nil ContentLength
// (unset by the server) is not trusted either way — the subsequent bounded read
// still enforces the cap.
func checkContentLength(contentLength *int64, limit int64, what string) error {
	if contentLength != nil && *contentLength > limit {
		return fmt.Errorf("%s: S3 object reports %d bytes, exceeds safety limit of %d (CSH-SEC-003)",
			what, *contentLength, limit)
	}
	return nil
}

// manifestLimits are the bounds a manifest must fit for a reader to accept it.
type manifestLimits struct {
	files, chunks          int
	jsonBytes, objectBytes int64
}

// writeLimits is what a manifest is checked against before it is written
// (#1035): the readers' limits above, so an upload never stores a manifest that
// restore, verify and info then refuse. Tests in this package lower it; nothing
// else changes it.
var writeLimits = manifestLimits{
	files:       MaxManifestFiles,
	chunks:      MaxManifestChunks,
	jsonBytes:   MaxManifestJSONBytes,
	objectBytes: MaxManifestObjectBytes,
}

// ErrManifestOverLimit marks a manifest that was not written because a reader
// would reject it (#1035).
var ErrManifestOverLimit = errors.New("manifest exceeds the readers' safety limits")

// checkWriteCounts refuses to write a manifest of upload uploadID with more
// files or chunks than a reader accepts (#1035). what names the manifest.
func checkWriteCounts(what, uploadID string, files, chunks int) error {
	if files > writeLimits.files {
		return overLimit(what, uploadID, fmt.Sprintf("it lists %d files", files), int64(writeLimits.files))
	}
	if chunks > writeLimits.chunks {
		return overLimit(what, uploadID, fmt.Sprintf("it lists %d chunks", chunks), int64(writeLimits.chunks))
	}
	return nil
}

// checkWriteJSON refuses manifest JSON, or the JSON wrapper of an encrypted
// manifest, larger than a reader decompresses (#1035).
func checkWriteJSON(what, uploadID string, n int) error {
	if int64(n) > writeLimits.jsonBytes {
		return overLimit(what, uploadID, fmt.Sprintf("its JSON is %d bytes", n), writeLimits.jsonBytes)
	}
	return nil
}

// checkWriteObject refuses a manifest object larger than a reader downloads
// (#1035).
func checkWriteObject(what, uploadID string, n int) error {
	if int64(n) > writeLimits.objectBytes {
		return overLimit(what, uploadID, fmt.Sprintf("the object is %d bytes", n), writeLimits.objectBytes)
	}
	return nil
}

func overLimit(what, uploadID, measured string, limit int64) error {
	return fmt.Errorf("%w: not writing the %s of upload %s: %s, over the limit of %d, so restore, verify and info would reject it",
		ErrManifestOverLimit, what, uploadID, measured, limit)
}
