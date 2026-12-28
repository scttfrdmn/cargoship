## cargoship lifecycle

Manage S3 lifecycle policies for cost optimization

### Synopsis

Manage S3 lifecycle policies to automatically optimize storage costs.

CargoShip provides predefined lifecycle policy templates optimized for different
use cases, or you can create custom policies based on your access patterns.

A template applies to the prefix your uploads use (--prefix, the part after the
bucket in s3://bucket/prefix). Its transitions move only archive chunks, which
carry the object tag cargoship-object=chunk. Manifests are never transitioned,
so sync, list, info, verify and restore keep working without a thaw.

--prefix goes with --template only. --remove, --export, --import and showing
the rules act on the whole bucket, whatever the prefix, so a --prefix with them
is a usage error (exit 2), as is a --bucket, --prefix or --region with
--list-templates, which reads no bucket.

Chunks are tagged only when you opt in: upload or sync with --tag-chunks
(ghostship: tag_chunks: true), which needs s3:PutObjectTagging. For data
already uploaded without the tag, run 'cargoship lifecycle tag-existing
s3://bucket/prefix' once. Untagged chunks stay in the class they were uploaded
in.

The compliance-retention template also DELETES every object under the prefix,
chunks and manifests, 2,555 days (about 7 years) after it was written. It needs
a non-empty --prefix.

--estimate-size GB estimates what --template would save on that much data, and
applies nothing: nothing is written to the bucket. It compares a month in
STANDARD with a month in the template's last class, priced for the bucket's
region live from the AWS Price List where the credentials allow, else from
CargoShip's built-in table (said on stderr), and net of the config file's
contract pricing. Run the same command without --estimate-size to apply the
template. The size is stored as the --estimate-objects objects, else one per
100 MiB, as the budget gate assumes for a chunked upload. That is low for
smaller objects, such as a direct upload's files or a small incremental
version's chunks. For the count, pass --estimate-objects the prefix's object
count from S3's listing or Storage Lens, which counts every version's
chunks; the Objects line of "cargoship estimate" on the source counts one
full upload.

The objects' sizes aren't known, so the last class's month is the most S3
can bill them there, and the savings the least. Each object moved to GLACIER
or DEEP_ARCHIVE pays 40 KB of overhead, and each moved to STANDARD_IA or
ONEZONE_IA at least 128 KB. One under 128 KB stays in STANDARD under the
bucket's all_storage_classes_128K transition minimum, S3's default, and moves
to GLACIER or DEEP_ARCHIVE under varies_by_storage_class; the estimate holds
under either. For a template that moves chunks to INTELLIGENT_TIERING, it
counts the class's monitoring fee, $0.0025 per 1,000 objects of 128 KB or
more a month, on no more of the objects than the size holds at 128 KB each,
and with the count assumed it also says the most the fee can be, with every
object at 128 KB. It prices the class at its Frequent Access tier,
STANDARD's price, which is the most it costs: objects S3 moves to its colder
tiers cost less. KB, MiB and GB are binary units, as AWS bills them: 1,024
bytes, 2^20 bytes and 2^30 bytes.

Examples:
  # List available policy templates
  cargoship lifecycle --list-templates

  # Apply archive optimization to uploads under s3://my-bucket/backup
  cargoship lifecycle --bucket my-bucket --prefix backup --template archive-optimization

  # Apply a template to the whole bucket
  cargoship lifecycle --bucket my-bucket --prefix "" --template intelligent-tiering

  # Estimate a template's savings on 100 GB, without applying it
  cargoship lifecycle --bucket my-bucket --prefix backup --template archive-optimization --estimate-size 100

  # Back up the bucket's lifecycle rules, and restore them later
  cargoship lifecycle --bucket my-bucket --export policy.json
  cargoship lifecycle --bucket my-bucket --import policy.json

  # Remove lifecycle policy
  cargoship lifecycle --bucket my-bucket --remove

```
cargoship lifecycle [flags]
```

### Options

```
      --bucket string          S3 bucket name (required unless listing templates)
      --estimate-objects int   With --estimate-size, the objects the size is stored as, which the last class bills each of (0: assume one per 100 MiB, which is low for smaller objects, such as a direct upload's files)
      --estimate-size float    Estimate --template's monthly savings on this many GB, without applying it (writes nothing)
      --export string          Export the bucket's lifecycle rules to a file, as S3 returns them
  -h, --help                   help for lifecycle
      --import string          Import rules from a file (an --export, or a template); rules with other IDs are kept
      --list-templates         List available policy templates (reads no bucket)
      --prefix string          Upload prefix the template applies to (s3://bucket/PREFIX); required with --template, "" for the whole bucket, and only with it
      --region string          AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
      --remove                 Remove every CargoShip lifecycle rule in the bucket, whatever its prefix (rules with other IDs are kept)
      --template string        Lifecycle policy template to apply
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
  -v, --verbose                      Enable verbose output
```

