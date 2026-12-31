# Example 3: Extracting a file from a chunk

(The directory name is older than the program.)

Extracts one file from a local `.tar.zst` chunk, using only `archive/tar` and
`klauspost/compress/zstd`. It streams the chunk, so memory stays small whatever
the chunk's size.

## Running it

```bash
go run . /path/to/chunk-0.tar.zst /data/project/notes.txt ./output/ 1532
# writes ./output/notes.txt (the base name only)
```

The second argument is the tar entry name. That is the file's `path` in the
manifest: its absolute source path, in `/` form. The fourth is the size the
manifest records for it: its `size`, or for a part of a split file the part's
`length`. Example 2 tells you which chunk holds a file, and example 4 downloads
the chunk.

The example refuses a member whose tar header records another size than that.
Such a member holds other bytes than the manifest records: the file changed
while it was uploaded, or the chunk is corrupt.

## What a chunk is

A chunk is a POSIX tar stream. It is usually wrapped in zstd (`.tar.zst`). A chunk
of already-compressed files is stored as a plain `.tar`, which this example
doesn't read: open it with `archive/tar` alone. See
[Archive layout](https://cargoship.app/reference/format/archive-layout) and
[Compression](https://cargoship.app/reference/format/compression).

The example doesn't verify the chunk. A reader should compare the downloaded
object's SHA-256 with the chunk's `checksum` in the manifest, when it records one,
before it extracts anything.
