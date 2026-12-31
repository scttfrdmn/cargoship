# CargoShip library examples

Five small Go programs that read CargoShip archives with the `pkg/manifest`
package and the standard library, without the `cargoship` CLI. They show what a
tool such as [ObjectFS](https://github.com/scttfrdmn/objectfs) needs: parse a
manifest, find a file, fetch its chunk, and extract it.

**The API reference is
[Reading archives (Go library)](https://cargoship.app/reference/format/library-api).**
The format is specified in the
[Archive & Manifest Format Spec](https://cargoship.app/reference/format/): the
[manifest schema](https://cargoship.app/reference/format/manifest) and the
[archive layout](https://cargoship.app/reference/format/archive-layout). This
README covers only how to run the examples.

## The examples

The directory names are older than the programs, so go by the description.

| Directory | What it does | Needs AWS |
|-----------|--------------|-----------|
| [`01-simple-upload`](01-simple-upload/) | Loads a manifest and prints its metadata, totals and first files. | No |
| [`02-compression`](02-compression/) | Looks up files with `ManifestQuery`: `FindFile` for an exact path, `ListFiles` for a glob, and a directory listing. | No |
| [`03-manifest`](03-manifest/) | Extracts one file from a local `.tar.zst` chunk with `archive/tar` and zstd. | No |
| [`04-multiregion`](04-multiregion/) | Downloads a manifest and one chunk from S3 with the AWS SDK v2. | Yes |
| [`05-progress`](05-progress/) | Checks a manifest's internal consistency: required fields, totals, file→chunk and chunk→shard references, duplicate paths. | No |

## Running them

Each example is its own Go module. Its `go.mod` replaces
`github.com/scttfrdmn/cargoship` with the checkout three levels up, so it builds
against the code next to it. Run the examples from a clone of this repository,
with the Go version in the root `go.mod`:

```bash
cd examples/library-usage/01-simple-upload
go run . /path/to/manifest.json.gz
```

CargoShip stores each upload's manifest as `manifest.json.gz`, under
`PREFIX/uploads/UPLOAD_ID/`. The examples that read a manifest take that file as
it is: a path ending in `.gz` is decompressed, and any other path is read as plain
JSON (`manifest.LoadManifestFromFile`). Fetch one with any S3 client, or with
example 04.

| Example | Arguments |
|---------|-----------|
| 01 | `MANIFEST` |
| 02 | `MANIFEST PATH`, `MANIFEST 'GLOB'` or `MANIFEST DIR/` |
| 03 | `CHUNK.tar.zst PATH OUTPUT_DIR` |
| 04 | `s3://BUCKET/PREFIX/uploads/UPLOAD_ID/manifest.json.gz CHUNK_FILE_NAME CACHE_DIR` |
| 05 | `MANIFEST` |

- **`PATH`** is a file's `path` in the manifest, which is also its tar entry name
  in the chunk: the file's absolute source path, in `/` form.
- **`GLOB`** follows `filepath.Match`, tried against the full path and then the
  base name, so `'*.log'` finds `logs/app.log`. `*` doesn't cross a `/`.
- **`CHUNK_FILE_NAME`** is the last part of a chunk's `s3_key`, such as
  `chunk-0.tar.zst`. Example 04 looks it up in the manifest and downloads that
  key, using the default AWS credential chain.

## Limits of the examples

They are short on purpose. A real reader needs to handle more:

- **Example 03 reads only `.tar.zst` chunks.** A chunk of already-compressed
  files is a plain `.tar`; read it with `archive/tar` directly. See
  [Compression](https://cargoship.app/reference/format/compression).
- **Example 03 reads the whole chunk.** A framed chunk (format 2.1) lets a reader
  fetch only the frames that hold a file, one or several, after checking the tar
  header before its data; see the random-access tip in the
  [library reference](https://cargoship.app/reference/format/library-api#extracting-a-file-from-a-chunk).
- **Nothing here verifies checksums.** Compare a downloaded chunk's SHA-256 with
  its `checksum` in the manifest, when the manifest records one, before you
  extract from it. Example 05 checks
  that the manifest is consistent with itself, not that the chunks exist or are
  intact. `cargoship verify --deep` does both.
- **Encrypted manifests** need the KMS-decrypting loader,
  `manifest.DownloadFromS3WithDecryption`. See
  [Encryption metadata](https://cargoship.app/reference/format/encryption).
- **Direct uploads** have no chunks: each file is its own object at its `s3_key`.
  Examples 01, 02 and 05 handle them. Examples 03 and 04 are for chunked
  uploads.

## Using CargoShip as a library

```bash
go get github.com/scttfrdmn/cargoship@latest
```

```go
import "github.com/scttfrdmn/cargoship/pkg/manifest"

m, err := manifest.LoadManifestFromFile("manifest.json.gz")
if err != nil {
	return err
}
q := manifest.NewManifestQuery(m)
f := q.FindFile(path)     // *manifest.FileEntry, or nil
logs := q.ListFiles("*.log")
```

The project is on 0.x, so pin the release you tested. Which packages are stable
is in [API stability & versioning](https://cargoship.app/project/versioning).

## Adding an example

1. Create `examples/library-usage/NN-name/` with `main.go`, `README.md` and a
   `go.mod` that replaces the root module, as the others do.
2. Run `go mod tidy` in it. CI checks that every nested module resolves against
   the root module (`scripts/ci/check-nested-modules.sh`).
3. Add it to the table above.
