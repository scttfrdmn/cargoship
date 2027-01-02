## cargoship verify

Check an upload's manifest; with --deep, re-read and re-hash its stored data

### Synopsis

Verify the integrity of a CargoShip upload, at one of three depths.

By default, verify checks the manifest. It downloads the manifest and runs its
validation: the version and metadata are present, and the shard counts, chunk
and file references, file counts and size totals agree. It also reports which
checksums the manifest records: each chunk's, either for the whole object or,
for a framed chunk, one per frame, and each file's own. It warns only about
data --deep would have no checksum to check. It does NOT read the stored data.
For a plaintext manifest it HEADs a few of the data objects it names, up to
three of a version's, to see how they are stored (see below). When S3 has no
object at a key it HEADs, nor at any other key a read looks for that object
at, verify names the key and fails: restore can't read the object. A HEAD S3
refuses proves nothing, since S3 refuses a HEAD of a missing object to a
caller without s3:ListBucket, so that check is "not checked". Only --deep
reads every object, so a pass can't detect every chunk that is missing, nor
one that is corrupted or replaced in S3. A pass means the manifest is
consistent, not that the data is intact.

--deep checks the data. It downloads every stored object, recomputes its
SHA-256 and compares it with the checksums recorded at upload time, then reads
each chunk's files and checks each one. This is the check that proves the bytes
in S3 are the bytes that were uploaded. It costs GET requests and the egress of
the whole upload, and an object in GLACIER, DEEP_ARCHIVE or an
INTELLIGENT_TIERING archive tier has to be restored before it can be read.

--quick checks less than the default: the manifest's version, metadata and
shard counts only. It can't be combined with --deep (exit 2).

A direct upload stores each file as its own object, with no chunks or shards.
Its manifest records each file's SHA-256 checksum. The default check reports
how many files have one, and --deep downloads each file's object and checks it
against it.

For a version written by sync, verify validates each version of the chain, and
--deep verifies the merged dataset that version restores.

An encrypted manifest (--encrypt-manifest) is authenticated; nothing
authenticates a plaintext one. When an upload's data is stored under a KMS key
and its manifest, or one of its version chain's, is plaintext, --deep also
checks that each such manifest object is stored under the key of the data it
decides, as CargoShip has stored it since v0.44.0: its own data, or for a
version that stores none, the version before it's. One stored without the key
may have replaced an encrypted manifest, so --deep fails. A manifest written
before v0.44.0 can't be checked this way and gets a warning.
--trust-plaintext-manifest accepts one you know is genuine. Without --deep,
verify reads no data, so it can't refuse the manifest. It reads how the data
is stored, with HEADs of up to three of each version's data objects, from the
version read down its chain until one is under a KMS key, and warns when
--deep would refuse the manifest read.

Give several upload URLs and verify checks each of them in turn, all of them
whatever any one finds, and fails if any does. An upload given twice is
verified once, with a warning. Every URL is parsed before any upload is read.
--bucket, --prefix and --upload-id apply to each URL, and one that disagrees
with a URL is a usage error.

Examples:
  # Check the manifest (fast: reads no stored data)
  cargoship verify s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718

  # Re-read and re-hash the stored data
  cargoship verify s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718 --deep

  # The same upload, addressed with flags
  cargoship verify --bucket my-bucket --prefix cargoship --upload-id 20261201-a1b2c3d4e5f60718

  # Metadata and shard counts only
  cargoship verify s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718 --quick

  # Verbose output with detailed errors
  cargoship verify s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718 --verbose

  # Two uploads, each checked
  cargoship verify s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718 s3://my-bucket/cargoship/uploads/20261202-e5f6a7b8c9d0e1f2

Exit Codes:
  0 - All checks passed
  1 - Verification failed (errors found, in any upload given)
  2 - Usage error (no bucket or upload ID, an invalid S3 URL, an unknown flag)


```
cargoship verify [s3://bucket/prefix/uploads/upload-id ...] [flags]
```

### Options

```
      --allow-relocated              Read an upload copied or moved here whose manifest records another upload ID, from its own objects (keys under the recorded upload's uploads/<id>/ are read under this upload's)
  -b, --bucket string                S3 bucket name (or provide S3 URL as argument)
      --deep                         Deep verification: re-download stored objects and recompute checksums against the manifest (data-level integrity)
  -h, --help                         help for verify
  -p, --prefix string                S3 prefix for upload (default: empty)
      --quick                        Quick validation (metadata only, fast)
  -r, --region string                AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
      --trust-manifest-key key-arn   Trust an encrypted manifest sealed under this KMS key (a key ARN or key ID, not an alias; repeatable, or a comma list) as its dataset's, as after a key rotation; without it, one sealed under another key than the version it builds on, or its data, is not trusted
      --trust-plaintext-manifest     Accept a plaintext manifest that isn't stored under the KMS key of its upload's data (written by a CargoShip older than v0.44.0, or by hand); without it one is refused, as it may have replaced an encrypted manifest
  -u, --upload-id string             Upload ID to verify (or provide S3 URL as argument)
  -v, --verbose                      Show detailed error and warning information
```

### Options inherited from parent commands

```
      --allow-public-observability   Permit the pprof/Prometheus endpoints to bind a non-loopback (public) interface; they are unauthenticated, so this exposes them to the network
      --context string               Override execution context (local, repl)
      --cpu-profile                  Write a CPU profile of the run to a file in the temp directory, whose path is logged. Not --profile, which names the AWS profile on the commands that have one
      --memory-limit string          Soft memory limit for the run, such as 4GiB (Go's runtime limit). The run is slower, but less likely to run out of memory; set it only if a run has memory problems
      --pprof                        Enable runtime profiling HTTP endpoint at localhost:6060
      --pprof-addr string            Address for runtime profiling HTTP endpoint (default "localhost:6060")
  -t, --trace                        Enable trace messages in output
```

