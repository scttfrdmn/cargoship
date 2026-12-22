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

Before it tags anything, in a dry run too, it judges each object it would tag
outside the roots of the uploads whose manifests name it (each one's
uploads/&lt;id&gt;/, and its root under the prefix with its // or . or .. collapsed,
where a direct upload before v0.52.0 stored its files, and a resume kept copies
of them; one in another upload's root that upload's manifest doesn't name is
outside them), where S3 stores it: at the key a manifest names, at another key
restore reads it at, such as the key a release before #1637 read a chunk at, or
at such a copy (https://github.com/scttfrdmn/cargoship/issues/2770). A manifest
planted under the prefix by anyone who may write there can name any object of
the bucket, and every lifecycle rule that selects the tag transitions or expires
what carries it. Each such object that isn't provably the naming upload's is
kept untagged and named, with why, in the report and in --json's kept_objects,
and the rest are tagged; the run then exits 1. One in the uploads/&lt;id&gt;/ of
another upload here whose root holds no manifest
is tagged only when a manifest that names it records that a prune compacted it,
which names its pruned ancestors' objects in their roots: otherwise it may be an
upload's still storing, which has saved no manifest yet. One in the root of an
upload here whose manifest can't be read is kept.

A direct upload before v0.31.0 stored each file at &lt;prefix&gt;/&lt;path&gt;, and a
balance --execute of a release from v0.42.0 to v0.51.1 stored the chunks it made
at the key such a release read them at, under the prefix "uploads" or in a
bucket named "uploads": once you have checked that the manifests are genuine,
--allow-outside-objects tags those in no upload's root, and names each. It
changes nothing else: one in the root of another upload, whose manifest is
stored there at any depth, or of an upload that holds no manifest yet, as a run
still storing it may not, in a tree another root of which holds one, is kept
with it too, by every spelling of its key (rooted, and under the prefix with its
// or . or .. collapsed or not). An upload-shaped root is in no upload's root
only in a tree none of whose roots holds a manifest. One that already carries
the tag is judged as any other, every run, so those in no upload's root need the
flag each time: a kept one is named with the tag it carries, which tag-existing
never removes.

Under a prefix with an interior // or a . or .. segment, it also tags the copy
of each direct-mode file that a resume kept where a direct upload before
v0.52.0 stored it, under the prefix with those collapsed, unless it may be
another upload's. A lifecycle rule on S3_URL doesn't reach those copies. A
root of them S3 denies listing is reported, and its copies left untagged.

It exits non-zero if any manifest can't be read, any object can't be tagged or
is kept untagged, or a root of those copies can't be listed for another reason,
after tagging everything it could. The identity needs s3:ListBucket,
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
      --allow-outside-objects   Also tag the objects the manifests name in no upload's root, at their keys or at the keys a release before #1637 read their chunks at, which tag-existing otherwise keeps untagged: the files of a direct upload before v0.31.0, at PREFIX/<path>, and the chunks a balance --execute from v0.42.0 to v0.51.1 made under the prefix "uploads" or in a bucket named "uploads". Check the manifests are genuine first: a planted one can name any object of the bucket. It changes nothing else: an object in an upload's root, in any spelling of its key, of a tree any root of which holds a manifest, that isn't provably the naming upload's is kept untagged with it too
      --dry-run                 Report what would be tagged without changing any tags
  -h, --help                    help for tag-existing
      --json                    Print the report as JSON
      --region string           AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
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

