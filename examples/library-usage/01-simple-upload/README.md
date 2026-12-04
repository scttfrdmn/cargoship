# Example 1: Reading a CargoShip manifest

Loads a manifest from disk with `manifest.LoadManifestFromFile` and prints:

- the upload's metadata: ID, timestamps, source path, host;
- its S3 location: bucket, prefix, region;
- its totals: files, bytes, chunks, shards;
- its compression settings;
- the first ten files, with their chunk and shard.

## Running it

```bash
go run . /path/to/manifest.json.gz   # as CargoShip stores it
go run . /path/to/manifest.json      # an uncompressed copy
```

A path ending in `.gz` is decompressed first. The loader also refuses a manifest
from a newer major format version, or one with more files or chunks than the
format allows.

## Finding a file's data

1. Find the file in `Files`. Its `ChunkID` names the chunk that holds it.
2. Find that chunk in `Chunks`. Its `S3Key` is the object to download.

A direct upload has no chunks: each file's own `S3Key` is its object. Example 2
does the lookup with `ManifestQuery`, and example 3 extracts a file from a chunk.

The fields are specified in the
[manifest schema](https://cargoship.app/reference/format/manifest).
