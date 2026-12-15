// Package zstdlimit opens the zstd decoders CargoShip reads with, each bounded
// to the window its input can declare (#2303).
//
// klauspost/compress's decoder accepts a window of up to 512 MiB by default,
// and sizes its history buffer to the window a frame declares before it
// decodes or checks anything. So a crafted or corrupt frame of 10 bytes that
// declares a 512 MiB window made each decoder allocate 512 MiB: about 8 GiB
// across the 16 chunk groups a restore decodes at once, enough to get a
// restore or a verify --deep killed for running out of memory. A frame that
// declares more than the bound now fails at once, with
// zstd.ErrWindowSizeExceeded or zstd.ErrDecoderSizeExceeded (IsWindowError).
package zstdlimit

import (
	"errors"
	"fmt"
	"io"

	"github.com/klauspost/compress/zstd"
)

// ChunkWindow is the largest window a decoder of data CargoShip wrote
// accepts: 8 MiB. Every release, from v0.3.1 on, writes with
// klauspost/compress v1.18.0 or later at the library's default window, which
// is 8 MiB at every level but SpeedFastest's 4 MiB, and sets no window of its
// own (TestSources_NoWriterRaisesTheWindow). The cross-version fixtures'
// chunks each declare 8 MiB. It is also the least window the frame path's
// bound allows (frameDecodeFloor, #1430, #2033). The 16 chunk groups of a
// restore then hold at most 128 MiB of history between them.
const ChunkWindow = 8 << 20

// ForeignWindow is the largest window a decoder of an archive CargoShip
// didn't write accepts: 128 MiB, the window of `zstd --long` (window log 27)
// and of the zstd CLI's --ultra levels. Such an archive is one a user
// migrates (pkg/extraction). A larger window, from --long=28 or more, fails
// with ForeignWindowError's advice.
const ForeignWindow = 128 << 20

// NewReader returns zstd.NewReader(r, opts...) bounded to ChunkWindow, for
// data CargoShip wrote: a chunk, a frame, a compressed object. opts are
// applied after the bound, so a caller may lower it, or raise the output cap
// of DecodeAll (zstd.WithDecoderMaxMemory) above ChunkWindow, which it must
// for any output larger than that. A stream's output isn't capped.
func NewReader(r io.Reader, opts ...zstd.DOption) (*zstd.Decoder, error) {
	return newBounded(r, ChunkWindow, opts)
}

// NewForeignReader is NewReader bounded to ForeignWindow, for an archive
// CargoShip didn't write.
func NewForeignReader(r io.Reader, opts ...zstd.DOption) (*zstd.Decoder, error) {
	return newBounded(r, ForeignWindow, opts)
}

// newBounded is zstd.NewReader(r, opts...) bounded to window. For a stream,
// WithDecoderMaxMemory bounds the window, and the content size of a frame
// that declares one in place of a window (single segment), which
// WithDecoderMaxWindow alone lets through until the first block. For
// DecodeAll it caps the output.
func newBounded(r io.Reader, window uint64, opts []zstd.DOption) (*zstd.Decoder, error) {
	bounded := make([]zstd.DOption, 0, 2+len(opts))
	bounded = append(bounded, zstd.WithDecoderMaxWindow(window), zstd.WithDecoderMaxMemory(window))
	return zstd.NewReader(r, append(bounded, opts...)...)
}

// IsWindowError reports whether err is a decoder's refusal of a frame that
// declares a window, or a single-segment content size, above its bound.
func IsWindowError(err error) bool {
	return errors.Is(err, zstd.ErrWindowSizeExceeded) || errors.Is(err, zstd.ErrDecoderSizeExceeded)
}

// ForeignWindowError is err, a NewForeignReader decoder's IsWindowError,
// with what to do about it; any other err is returned as it is. window is
// what the archive's first frame declares (FrameWindow), or 0 when unknown:
// it is named when it is above the bound, so it is the one refused.
func ForeignWindowError(err error, window uint64) error {
	if !IsWindowError(err) {
		return err
	}
	declared := "a zstd window"
	if window > ForeignWindow {
		declared = fmt.Sprintf("a %d MiB zstd window", window>>20)
	}
	return fmt.Errorf("the archive declares %s, above the %d MiB that is decoded (zstd --long=28 or more "+
		"writes one): decompress it first with `zstd -d --long=31`, and migrate the .tar, or recompress it with "+
		"--long=27 or less: %w", declared, ForeignWindow>>20, err)
}

// frameMagic starts every zstd frame.
const frameMagic = "\x28\xb5\x2f\xfd"

// MaxFrameHeader is the most bytes FrameWindow needs: the magic, the frame
// header descriptor, the window descriptor, a dictionary ID and a content
// size.
const MaxFrameHeader = 4 + 1 + 1 + 4 + 8

// FrameWindow returns the window the zstd frame that hdr begins declares,
// and whether hdr begins one: its window descriptor's, or, for a single-
// segment frame, its content size. hdr need hold only the frame's first
// MaxFrameHeader bytes.
func FrameWindow(hdr []byte) (uint64, bool) {
	if len(hdr) < 5 || string(hdr[:4]) != frameMagic {
		return 0, false
	}
	fhd := hdr[4]
	single := fhd&(1<<5) != 0
	pos := 5
	if !single {
		if len(hdr) < pos+1 {
			return 0, false
		}
		wd := hdr[pos]
		base := uint64(1) << (10 + uint64(wd>>3))
		return base + base/8*uint64(wd&7), true
	}
	pos += [4]int{0, 1, 2, 4}[fhd&3] // dictionary ID
	size := [4]int{1, 2, 4, 8}[fhd>>6]
	if len(hdr) < pos+size {
		return 0, false
	}
	var fcs uint64
	for i := range size {
		fcs |= uint64(hdr[pos+i]) << (8 * i)
	}
	if size == 2 {
		fcs += 256
	}
	return fcs, true
}
