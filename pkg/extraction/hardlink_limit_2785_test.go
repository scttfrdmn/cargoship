package extraction

import (
	"errors"
	"fmt"
	"testing"
)

// TestExtract_HardLinksStopAtTheByteLimitWhereMaxEntriesBoundsTheInodes pins
// #2785. On a filesystem with a fixed inode table (ext2, ext3, ext4),
// migrate sets MaxEntries and no EntryBlocks, and a hard link the
// extraction made counted nothing against either limit: no block, as
// cost(0) is 0 there, and no inode, as a link creates none. So an archive
// of a file and millions of links to it, a few KiB of zstd, made directory
// entries until they filled the disk. Each hard link the extraction makes
// now counts an entry block against MaxBytes, as on any other filesystem,
// and the extraction stops at the limit.
func TestExtract_HardLinksStopAtTheByteLimitWhereMaxEntriesBoundsTheInodes(t *testing.T) {
	const (
		mib   = 1 << 20
		block = 4 << 10
	)
	links := []entry2736{{name: "a.bin", size: 1}}
	for i := range 1000 {
		links = append(links, entry2736{name: fmt.Sprintf("l%04d.bin", i), link: "a.bin"})
	}
	var e *Extractor
	_, _, err := extract2736(t, tar2736(t, true, links...), "links.tar.zst", mib, true, nil, func(x *Extractor) {
		e = x
		x.config.BlockSize, x.config.EntryBlock, x.config.MaxEntries = block, block, 1<<20
	})
	if !errors.Is(err, ErrMaxBytes) {
		t.Fatalf("a file and 1000 hard links to it, past 1 MiB at a 4 KiB block each, didn't fail with ErrMaxBytes: %v",
			err)
	}
	if e.written > mib {
		t.Errorf("it counted %d bytes written, past its %d-byte limit", e.written, mib)
	}
	// a.bin's byte takes a block, and each link one more: 255 fit in 1 MiB.
	if got, want := e.GetStats().HardLinksExtracted, mib/block-1; got != want {
		t.Errorf("it extracted %d hard links before the limit, want %d", got, want)
	}
}
