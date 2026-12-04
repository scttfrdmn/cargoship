# Example 5: Checking a manifest's consistency

(The directory name is older than the program.)

Loads a manifest and checks that it agrees with itself, with the example's own
`validateManifest` function:

1. a format version, an upload ID, a bucket and a region are set;
2. `total_files` and `total_chunks` match the entries;
3. every file references a chunk that exists (skipped for a direct upload, which
   has no chunks);
4. the shard count matches, and every chunk references a shard that exists;
5. `total_bytes` is the sum of the file sizes;
6. the compression ratio is between 0 and 1;
7. no file path appears twice.

It then prints a summary.

## Running it

```bash
go run . /path/to/manifest.json.gz
```

It exits 1 when a check fails.

## What it doesn't check

It reads only the manifest, so it can't tell whether the chunks exist in S3 or
are intact. Neither can a plain `cargoship verify`, which runs checks like these.
`cargoship verify --deep` downloads every stored object and checks its SHA-256
against the manifest.

The format is specified in the
[Archive & Manifest Format Spec](https://cargoship.app/reference/format/).
