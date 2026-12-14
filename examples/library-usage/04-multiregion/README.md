# Example 4: Downloading a manifest and a chunk from S3

(The directory name is older than the program. It has nothing to do with
`pkg/multiregion`.)

Downloads an upload's manifest from S3, finds one chunk in it by file name, and
downloads that chunk, with the AWS SDK v2 and the default credential chain.

## Running it

```bash
go run . s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718/manifest.json.gz chunk-0.tar.zst ./cache/
```

This downloads:

- the manifest, to `./cache/manifest.json.gz`;
- the chunk whose `s3_key` ends in `chunk-0.tar.zst`, for example
  `cargoship/uploads/20261201-a1b2c3d4e5f60718/shard-0/chunk-0.tar.zst`, to
  `./cache/chunk-0.tar.zst`.

The manifest is at `PREFIX/uploads/UPLOAD_ID/manifest.json.gz`, or under
`PREFIX/writers/WRITER_ID/uploads/…` for a writer-isolated upload. Use example 3
to extract a file from the chunk.

The example is for chunked uploads. In a direct upload each file is its own
object, at the file's `s3_key`. An encrypted manifest needs
`manifest.DownloadFromS3WithDecryption`; see
[Reading archives (Go library)](https://cargoship.app/reference/format/library-api).

## Caching

A filesystem on top of CargoShip, such as ObjectFS, would download the manifest
once, fetch chunks only when a file in them is read, and keep them in a local
cache, because one chunk holds many files.
