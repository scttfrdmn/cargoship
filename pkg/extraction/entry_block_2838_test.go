package extraction

import (
	"archive/tar"
	"bytes"
	"fmt"
	"runtime"
	"testing"
)

// TestExtract_WhatIsntAFilesContentCountsInTheEntryBlock pins the #2838
// review, 2. With BlockSize 64 KiB, as migrate sets it on XFS, btrfs or
// tmpfs with 64 KiB blocks, every entry an extraction creates counted a
// 64 KiB block at least, where no fixed table bounds the inodes
// (EntryBlocks): an empty file, a hard link, a symlink's target and a
// directory each. With EntryBlock 4 KiB, a regular file's content alone
// counts in BlockSize, and every other entry counts a 4 KiB block. Without
// EntryBlock, or with one not below BlockSize, BlockSize counts it all, as
// before.
func TestExtract_WhatIsntAFilesContentCountsInTheEntryBlock(t *testing.T) {
	const (
		kib   = 1 << 10
		block = 64 * kib
	)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	hdrs := []*tar.Header{
		{Name: "d/", Mode: 0o755, Typeflag: tar.TypeDir},
		{Name: "d/a.bin", Mode: 0o644, Typeflag: tar.TypeReg, Size: 1},
		{Name: "d/h.bin", Mode: 0o644, Typeflag: tar.TypeLink, Linkname: "d/a.bin"},
	}
	for i := range 10 {
		hdrs = append(hdrs, &tar.Header{Name: fmt.Sprintf("d/e%02d.bin", i), Mode: 0o644, Typeflag: tar.TypeReg})
	}
	entries := int64(1 + 1 + 10) // the directory, the hard link and the empty files
	if runtime.GOOS != "windows" {
		hdrs = append(hdrs, &tar.Header{Name: "d/s", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: "a.bin"})
		entries++
	}
	for _, h := range hdrs {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(make([]byte, h.Size)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name       string
		entryBlock int64
		want       int64
	}{
		{"an entry block of 4 KiB", 4 * kib, block + entries*4*kib},
		{"no entry block", 0, block + entries*block},
		{"an entry block not below the block", 2 * block, block + entries*block},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var e *Extractor
			_, _, err := extract2736(t, buf.Bytes(), "entries.tar", 1<<30, false, nil, func(x *Extractor) {
				e = x
				x.config.BlockSize, x.config.EntryBlock, x.config.EntryBlocks = block, tc.entryBlock, true
			})
			if err != nil {
				t.Fatalf("it failed: %v", err)
			}
			if e.written != tc.want {
				t.Errorf("it counted %d bytes written, want %d: a 64 KiB block for the byte of d/a.bin, and %d for each "+
					"of %d other entries", e.written, tc.want, (tc.want-block)/entries, entries)
			}
		})
	}
	if _, err := NewExtractor(&ExtractorConfig{S3Client: &mockS3Client{}, Bucket: "b", Key: "k.tar", OutputDir: t.TempDir(),
		EntryBlock: -1}); err == nil {
		t.Error("a negative EntryBlock was taken")
	}
}
