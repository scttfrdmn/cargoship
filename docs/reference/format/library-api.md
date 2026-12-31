# Reading archives (Go library)

CargoShip's manifest and encryption packages are importable, so a Go tool can
parse manifests, query files, download from S3, decrypt, and extract from chunks
without shelling out to the CLI. This page shows the real, current APIs against
the source structs on the other pages.

```go
import "github.com/scttfrdmn/cargoship/pkg/manifest"
```

::: tip Runnable examples
[`examples/library-usage`](https://github.com/scttfrdmn/cargoship/tree/main/examples/library-usage)
has five small programs that use these APIs. They load a manifest, look up files,
download a chunk, extract a file from it, and check a manifest's consistency.
:::

## Loading a manifest

### From the local filesystem

`LoadManifestFromFile` reads a manifest from disk, transparently handling gzip
for `.gz` paths:

```go
m, err := manifest.LoadManifestFromFile("manifest.json.gz") // or manifest.json
if err != nil {
	return err
}
fmt.Printf("upload %s: %d files, %d chunks\n",
	m.UploadID, m.TotalFiles, m.TotalChunks)
```

Lower-level parsers are available when you already have the bytes:

```go
m, err := manifest.FromJSON(jsonBytes)            // plain JSON
m, err := manifest.FromJSONCompressed(gzipBytes)  // gzip-compressed JSON
```

Every parser refuses a manifest whose `required_features` names a
[format feature](/reference/format/#format-features) this version of the package
doesn't know. Its error wraps `manifest.ErrNeedsNewerCargoship`, so you can test
for it with `errors.Is`.

### From S3

`DownloadFromS3` fetches the manifest for an upload, trying `manifest.json.gz`
first and falling back to `manifest.json`:

```go
cfg, err := config.LoadDefaultConfig(ctx)
if err != nil {
	return err
}
s3Client := s3.NewFromConfig(cfg)

m, err := manifest.DownloadFromS3(ctx, s3Client, "my-bucket", "production", "20260721-a1b2c3d4e5f60718")
if err != nil {
	return err
}
```

The arguments are `bucket`, `prefix` (empty string if none), and `uploadID`.

### From S3, encrypted

For KMS-envelope-encrypted manifests, use the decrypting variant with a KMS
client. It probes the encrypted keys first, then falls back to the plaintext
download:

```go
kmsClient := kms.NewFromConfig(cfg)
m, err := manifest.DownloadFromS3WithDecryption(
	ctx, s3Client, kmsClient, "my-bucket", "production", "20260721-a1b2c3d4e5f60718")
```

See [Encryption](/reference/format/encryption) for the envelope flow.

## Querying files

`NewManifestQuery` builds O(1) indices over the manifest for lookups. It indexes
by path, by `ContentHash`, by Git commit, and by DVC stage.

```go
q := manifest.NewManifestQuery(m)
```

### Exact path lookup

```go
f := q.FindFile("src/main.go") // *manifest.FileEntry, or nil if not found
if f != nil {
	fmt.Printf("%s is in chunk %d (shard %d): %s\n",
		f.Path, f.ChunkID, f.ShardID, f.S3Key)
}
```

### Glob matching

`ListFiles` returns entries matching a `filepath.Match` glob; it tries the full
path and then the basename, so `*.log` matches `dir/app.log`. An empty pattern
returns all files.

```go
logs := q.ListFiles("*.log")       // all .log files, anywhere
csvs := q.ListFiles("data/*.csv")  // CSVs directly under data/
all  := q.ListFiles("")            // every file
```

::: info `filepath.Match` semantics
`*` and `?` do not cross path separators, and `**` is not supported. For
recursive matching, filter the full `ListFiles("")` slice yourself.
:::

### By location, hash, commit, or DVC stage

```go
shardFiles := q.FilesInShard(0)  // []FileEntry in shard 0
chunkFiles := q.FilesInChunk(3)  // []FileEntry in chunk 3

f, ok := q.FindFileByHash("9e107d9d372bb6826bd81d3542a419d6") // by ContentHash (MD5)
byCommit := q.FindFilesByCommit("<40-char-sha>")              // []*FileEntry
byStage  := q.FindFilesByDVCStage("preprocess")              // []*FileEntry
```

### Summary and rollups

```go
s := q.GetSummary()  // ManifestSummary: totals, ratio, upload ID, timestamps
n := q.CountFiles()  // int64
sz := q.TotalSize()  // int64 (uncompressed bytes)
sh := q.GetShard(2)  // *ShardEntry, or nil
```

## Downloading a chunk

The manifest gives you the `s3_key` of any file's chunk. It is normally
relative to the manifest's prefix, so resolve it to the object key with
`manifest.ResolveObjectKey` (see [the archive layout](/reference/format/archive-layout)),
then fetch it:

```go
f := q.FindFile("src/main.go")
out, err := s3Client.GetObject(ctx, &s3.GetObjectInput{
	Bucket: aws.String(m.Bucket),
	Key:    aws.String(manifest.ResolveObjectKey(m.Prefix, m.Bucket, f.S3Key)),
})
if err != nil {
	return err
}
defer out.Body.Close()
// out.Body is the .tar.zst (or .tar) chunk stream
```

An archive an earlier release wrote can hold an object at another key. A sync
before v0.44.0 to a prefix typed with a trailing slash stored its chunks at
`<prefix>//uploads/…`, and under a prefix or in a bucket named `uploads`
`balance --execute` before v0.52.0 stored each chunk it made where that
release's resolution named it. Which key an entry's object is at, and which
other keys it may be at, follow from the entry and the release that wrote it,
so to read any archive, resolve a manifest's keys with
`manifest.NewObjectKeys(m, readPrefix)` rather than `ResolveObjectKey`. Its `Key` resolves an entry's `s3_key`: a
direct upload before v0.31.0 (format 2.1 and before) recorded each file's full
key, which is never joined with the prefix. Its `Alternates` returns the other
keys, in the order CargoShip's restore and `verify --deep` try them: the key's
`manifest.LegacySlashedKey`, then its `PriorObjectKey`, which only a chunk
`balance` made (`chunk-rebalance-{m}`) and a chunk an uploader before v0.16.0
recorded at the root of a bucket named `uploads` have. A miss at the key is a
NotFound, or an AccessDenied: S3 answers a request for a missing key 403 to a
caller without `s3:ListBucket`. `manifest.ReadAtAlternates` runs a request at
the key and, when it misses there, at each alternate, passing over one that
misses too, and returns the key it succeeded at:

```go
keys := manifest.NewObjectKeys(m, m.Prefix)
key := keys.Key(f.S3Key)
out, at, err := manifest.ReadAtAlternates(key, keys.Alternates(key),
	func(k string) (*s3.GetObjectOutput, error) {
		return s3Client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(m.Bucket), Key: aws.String(k)})
	})
if err != nil {
	return err
}
defer out.Body.Close()
if at != key {
	log.Printf("%s is at %s, where an earlier release stored it", key, at)
}
```

A prior key can hold another upload's object: the same upload copied to the
bucket root stores its objects at exactly the prior keys of the original's.
Don't delete or tag an object found at `at` unless `at == key` or it is the
`LegacySlashedKey`, or `manifest.NewStoredUploads(client,
bucket).Holding(ctx, at)` returns `""`, which means no upload's manifest is
stored in the upload folder `at` is in.

A version chain merged by `MergeChain` carries the prefix and bucket each
entry's own version records, so `NewObjectKeys` of the merged view resolves
each entry as that version, read on its own, resolves it (#2151). A version
written on a copy of its parent at another prefix reads the parent's files at
the copy. A version written on a copy in another bucket strips a chunk key
that an uploader before v0.16.0 recorded qualified with the parent's bucket,
or as a path-style URL of it, of that bucket. The merged view keeps each
entry's prefix and bucket in memory only, as it keeps which of its files'
keys are full keys (see `UnrecordableFullKeys`). A merged view written out,
with `ToJSON` or `UploadToS3`, and read back records only the newest
version's. It then reads an older version's keys by those, as a merged view
did before #2151, so merge the chain again from its versions instead of
storing the merged manifest. CargoShip's one known exception is `ghostship`'s
manifest cache, which stores the merged view of a fleet writer's chain.
Fleet prefixes aren't copied in normal use, and restore and verify merge the
chain from the stored manifests.
`BuiltOnMisreads(chain, bucket, prefix)` returns the objects of a chain that a
version written to `bucket` under `prefix` would read at other keys than
their own versions do; sync and incremental upload refuse to write such a
version. A chain every version of which records `prefix`, but for slashes,
and `bucket` isn't checked: it has none.

For an archive read from another prefix than the one its manifest records (a
copy or a move), pass that prefix as `NewObjectKeys`' `readPrefix`: `Key` and
`Alternates` then name the copy's objects.

## Extracting a file from a chunk

A chunk is a `tar` stream, optionally wrapped in one or more zstd frames. Branch
on the key extension (see [Compression](/reference/format/compression)), decode,
and scan the tar for your target entry. The pattern below mirrors CargoShip's own
example program and reads the whole chunk; it works regardless of framing because
concatenated zstd frames decode as one stream.

::: tip Random access (format 2.1)
When `ChunkEntry.Frames` is present, you can skip the whole-chunk download. A
file may span several frames: the archiver ends a frame at a file boundary, or
mid-file once it fills ([#502](https://github.com/scttfrdmn/cargoship/issues/502)).
So read a file's range across every frame that covers it. A file whose
`ArchiveOffset` is 0 has no usable offset, since a tar header always comes first
and a real data start is never 0. A duplicate
([#970](https://github.com/scttfrdmn/cargoship/issues/970)) has none, having no member of
its own: its bytes are the member whose SHA-256 is its `DuplicateOfHash`. Nor,
since v0.42.0, does a file a balance moved. Read either by the whole-chunk tar
walk below. A nonzero `ArchiveOffset` is usable only when the tar header that
ends there names the file: a balance before v0.42.0 kept a moved file's offset
into the tar of the chunk it left
([#903](https://github.com/scttfrdmn/cargoship/issues/903)). So for any other file:

1. Take each frame whose `[UncompressedOffset, UncompressedOffset+UncompressedSize)`
   overlaps the file's tar header and data, `[ArchiveOffset-512, ArchiveOffset+Size)`,
   in order.
2. Ranged-`GET` each one's `[CompressedOffset, CompressedOffset+CompressedSize)`,
   and check the bytes against its `Checksum`.
3. zstd-decode each frame on its own, and join the decoded frames.
4. Parse the 512 bytes that end at `ArchiveOffset` minus the first frame's
   `UncompressedOffset` as a tar header (`tar.NewReader(...).Next()`). If they
   aren't one, or it doesn't name the file (a split part's `{path}.part{N}`),
   read the file by the whole-chunk tar walk below.
5. Slice the joined bytes at `ArchiveOffset` minus the first frame's
   `UncompressedOffset`, for the file's `Size` (a split part's `Length`).

A reader that decodes only the frame holding `ArchiveOffset` gets a short read
of a file that spans frames
([#3140](https://github.com/scttfrdmn/cargoship/issues/3140)).
`SelectiveExtractor.BatchRestore` fetches just the one frame for a file whose
data lies within one, and slices it only where the 512 bytes before the data, in
that frame, are a tar header that names the file and records its size (since
v0.51.0, [#1427](https://github.com/scttfrdmn/cargoship/issues/1427)); a header that names it
with another size fails the restore. It reads the whole chunk, and finds the
member by name, for any other file: one that spans frames, or whose header is in
an earlier frame, names another member, or records a size of 0. It reads the
whole chunk for a split part and a duplicate too.
:::

```go
import (
	"archive/tar"
	"io"
	"strings"

	"github.com/klauspost/compress/zstd"
)

// extractFile writes the tar entry `name` from a chunk reader into `w`.
// `compressed` should be true for a .tar.zst chunk, false for a plain .tar.
func extractFile(chunk io.Reader, compressed bool, name string, w io.Writer) error {
	var tr *tar.Reader
	if compressed {
		zr, err := zstd.NewReader(chunk)
		if err != nil {
			return err
		}
		defer zr.Close()
		tr = tar.NewReader(zr)
	} else {
		tr = tar.NewReader(chunk)
	}

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return fmt.Errorf("file not found in chunk: %s", name)
		}
		if err != nil {
			return err
		}
		if hdr.Name == name {
			_, err := io.Copy(w, tr)
			return err
		}
	}
}
```

::: tip Split files use `.part{N}` entry names
For a file with `TotalParts > 1`, the tar entry names are `{path}.part0`,
`{path}.part1`, … and each carries `CARGOSHIP.*` PAX records (`hdr.PAXRecords`)
describing the offset and part index. Collect the parts and reassemble in offset
order — see [Split files](/reference/format/split-files).
:::

## Verifying integrity

- `ChunkEntry.Checksum` is the **SHA256 of the compressed chunk object** — hash
  the downloaded bytes and compare before extracting.
- `FileEntry.Checksum` is a per-file **SHA256** when present.
- `FileEntry.ContentHash` is **MD5** and exists only for DVC compatibility — do
  not use it as an integrity check.

## Decrypting a manifest directly

If you have an `EncryptedManifest` wrapper (from `manifest.encrypted.json`), the
`pkg/encryption` package decrypts it given a KMS client:

```go
import "github.com/scttfrdmn/cargoship/pkg/encryption"

var wrapper encryption.EncryptedManifest
if err := json.Unmarshal(data, &wrapper); err != nil {
	return err
}
plaintextJSON, err := encryption.DecryptManifestBytes(ctx, kmsClient, &wrapper)
if err != nil {
	return err // GCM auth failure = tampered data or wrong key
}
m, err := manifest.FromJSON(plaintextJSON)
```

## Related

- [Manifest schema](/reference/format/manifest) — the structs these APIs return.
- [Archive layout](/reference/format/archive-layout) — key scheme and container.
- [Encryption](/reference/format/encryption) — the envelope flow in detail.
