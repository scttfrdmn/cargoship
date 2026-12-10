## cargoship lifecycle tag-existing

Tag the chunks of existing archives so lifecycle templates tier them

### Synopsis

Tag the data objects of existing archives with cargoship-object=chunk.

The lifecycle templates transition only objects that carry that tag, so manifests
are never moved to a colder class. Uploads are tagged only with --tag-chunks
(ghostship: tag_chunks: true). Run this once for data uploaded without it,
including every archive from before v0.44.0.

It reads every upload's manifest under S3_URL (decrypting it with KMS when it
is encrypted) and tags only the chunk and direct-mode objects the manifest
references, resolved against the prefix the manifest was read from. Manifests
are never tagged. Tags already on an object are kept. Objects that already carry
the tag are left alone, so running it again is safe.

Under a prefix with an interior // or a . or .. segment, it also tags the copy
of each direct-mode file that a resume kept where a direct upload before
v0.52.0 stored it, under the prefix with those collapsed, unless it may be
another upload's. A lifecycle rule on S3_URL doesn't reach those copies. A
root of them S3 denies listing is reported, and its copies left untagged.

It exits non-zero if any manifest can't be read, any object can't be tagged or
a root of those copies can't be listed for another reason, after tagging
everything it could. The identity needs s3:ListBucket,
s3:GetObject, s3:GetObjectTagging and s3:PutObjectTagging (and kms:Decrypt for
encrypted manifests). --dry-run needs no write access.

Examples:
  # See what would be tagged
  cargoship lifecycle tag-existing s3://my-bucket/backup --dry-run

  # Tag them
  cargoship lifecycle tag-existing s3://my-bucket/backup --region us-west-2

```
cargoship lifecycle tag-existing S3_URL [flags]
```

### Options

```
      --dry-run         Report what would be tagged without changing any tags
  -h, --help            help for tag-existing
      --json            Print the report as JSON
      --region string   AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
```

### Options inherited from parent commands

```
      --allow-public-observability   Permit the pprof/Prometheus endpoints to bind a non-loopback (public) interface; they are unauthenticated, so this exposes them to the network
      --context string               Override execution context (local, repl)
      --memory-limit string          Soft memory limit for the run, such as 4GiB (Go's runtime limit). The run is slower, but less likely to run out of memory; set it only if a run has memory problems
      --pprof                        Enable runtime profiling HTTP endpoint at localhost:6060
      --pprof-addr string            Address for runtime profiling HTTP endpoint (default "localhost:6060")
      --profile                      Enable performance profiling. This will generate profile files in a temp directory
  -t, --trace                        Enable trace messages in output
  -v, --verbose                      Enable verbose output
```

