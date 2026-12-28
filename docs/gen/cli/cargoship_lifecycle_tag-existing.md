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
are never tagged. Tags already on an object are kept. An object that already
carries the tag isn't tagged again, but is judged as the others are: one it
keeps is listed in kept_objects, tag or not, or, for a resume's copy that was
judged and that no flag tags (below), in kept_cleaned_copies. So running it
again is safe.

Before it tags anything, in a dry run too, it judges each object it would tag
outside the roots of the uploads whose manifests name it (each one's
uploads/&lt;id&gt;/, in either form; one in another upload's root that upload's
manifest doesn't name is outside them), by every key S3 stores it at: the key a
manifest names, and each other key restore reads it at, such as the key a
release before #1637 read a chunk at. The copy of a direct file that a resume
kept is judged on its own (https://github.com/scttfrdmn/cargoship/issues/2770). A manifest planted under
the prefix by anyone who may write there can name any object of the bucket, and
every lifecycle rule that selects the tag transitions or expires what carries
it. Each such object that isn't provably the naming upload's is kept untagged
and named, with why, in the report and in --json's kept_objects, and the rest
are tagged. The run then exits 1 if --allow-outside-objects would tag one of
those kept that doesn't already carry the tag. One no flag tags fails
nothing, as no flag changes what is done with it, and neither does one that
already carries the tag, as one tagged by hand once checked does, nor a
resume's copy in the naming upload's root under the prefix with its // or .
or .. collapsed that S3 denies listing, as it does a role whose
s3:ListBucket reaches the prefix as typed alone. A direct file there fails
the run, as before v0.55.0, and the flag tags it. One that a read it needed
to judge failed for, with an error other than a denial or a not-found, such
as a throttle (503 SlowDown) or a 5xx, is kept whatever the flags, naming the
error, and fails the run, as before v0.55.0: run it again once S3 answers
(https://github.com/scttfrdmn/cargoship/issues/2864). When none of those kept
fails the run, they are summed up on stderr as a warning, as a failing
run's error sums them up, and --json's kept_other_uploads counts those no flag
tags, 0 included, for a scheduled run that checks only its exit code
(https://github.com/scttfrdmn/cargoship/issues/2795). A version
that names another upload's objects may have been planted by anyone who may
write under the prefix: find out who wrote the manifests that name a kept
object before you tag it, or anything else, by hand. It lists no uploads/
tree to judge one, but
reads the tags (a GET) at each other key of each judged object outside the
roots of the uploads that name it, to tell whether S3 stores it there too. A
key S3 answers NotFound for, or whose current version is a delete marker, is
taken as not stored. One with a key whose tags S3 denies reading is kept: it
may be stored there. So is one in a root S3 denies listing, where whether
another upload's manifest is stored can't be told, unless another spelling
of that root (rooted, or under the prefix with its // or . or .. collapsed or
not) holds a manifest: every spelling is listed, and one that holds a
manifest keeps it whatever the flags.

One in a rooted spelling of the naming upload's roots, /p/uploads/&lt;id&gt;/, where
a release before v0.44.0 stored the uploads of s3://b//p, their manifests
included, is kept while a manifest is stored there. So is one in the naming
upload's root under the prefix with its // or . or .. collapsed,
x/y/uploads/&lt;id&gt;/ under x//y, where a direct upload before v0.52.0 stored its
files, and a resume kept copies of them: a direct upload to x/y stores its
files there too, and its manifest once it saves one. One in the root
of an upload here whose manifest can't be read, or that holds another upload's
manifest, is kept.
One in the root of an upload in another dataset's uploads/ tree, nested in the
prefix, beside it or its parent's, or a rooted one, in any spelling of its key
(rooted, and under the prefix with its // or . or .. collapsed or not), is kept
whatever the flags: it may be that upload's. That includes a genuine chunk
a balance --execute from v0.42.0 to v0.51.1 stored under the prefix "uploads",
and a file a direct upload before v0.31.0 stored at an upload-shaped path. It
isn't transitioned, so it is billed at its storage class until it is removed,
or tagged by hand once checked.

--allow-outside-objects tags, and names, each object in no upload's root, as a
direct upload before v0.31.0 stored each file at &lt;prefix&gt;/&lt;path&gt;, and a balance
--execute of a release from v0.42.0 to v0.51.1 in a bucket named "uploads"
stored the chunks it made; and each in the uploads/&lt;id&gt;/ of another upload
here whose root holds no manifest, as an upload still storing has saved none
yet, and a version a prune compacted names its pruned ancestors' objects in
theirs, which a planted manifest can claim as it claims any key; and each in
a rooted spelling of the naming upload's roots that holds no manifest, as an
upload a release before v0.44.0 stored there, interrupted, may yet be resumed,
and a resume from v0.44.0 to v0.51.1 stored a direct upload's files there; and
each in the naming upload's root under the prefix with its // or . or ..
collapsed that holds no manifest, as a direct upload before v0.52.0 stored its
files there, and a resume kept copies of them, but a direct upload to the
prefix so collapsed still storing has saved none yet, and a manifest planted
under the prefix can claim its ID; and
each with
another key whose tags S3 denies reading, as S3 does for a key that doesn't
exist where your s3:ListBucket doesn't reach (a role scoped to s3:prefix p/*
is denied each /p/uploads/&lt;id&gt;/ twin of an upload that records the rooted
prefix /p): with the flag a denied key reads as not stored; and each in a
root S3 denies listing, as it does a role whose s3:ListBucket is scoped to
p/* each /p/uploads/&lt;id&gt;/, and no other spelling of it holds a manifest:
with the flag that root reads as holding none. Check first that the manifests are genuine: with the flag you also
vouch that nothing is
storing to the prefix, or to it with its // or . or .. collapsed, so don't
pass it while a fleet writer stores there. It changes nothing else. One that already carries the
tag is judged as any other, every run: a kept one is named with the tag it
carries, which tag-existing never removes, and fails nothing.

Under a prefix with an interior // or a . or .. segment, it also tags the copy
of each direct-mode file that a resume kept where a direct upload before
v0.52.0 stored it, under the prefix with those collapsed, judged as any
other object in that root: only --allow-outside-objects tags it while the
root holds no manifest. One no flag tags, as in a root that holds a
manifest, is named in --json's kept_cleaned_copies, and fails nothing. A
lifecycle rule on S3_URL doesn't reach those copies. A root of them S3
denies listing is reported, and its copies left untagged.

It exits non-zero if any manifest can't be read, any object can't be tagged or
is kept untagged where --allow-outside-objects would tag it, or a root of
those copies can't be listed for another reason,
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
      --allow-outside-objects   Also tag the objects the manifests name that tag-existing otherwise keeps untagged: those in no upload's root, at their keys or at the keys a release before #1637 read their chunks at, as the files of a direct upload before v0.31.0, at PREFIX/<path>, and the chunks a balance --execute from v0.42.0 to v0.51.1 made in a bucket named "uploads"; those in a root of the prefix's uploads/, or a naming upload's rooted root (/PREFIX/uploads/<id>/) or its root under the prefix with its // or . or .. collapsed, that holds no manifest, as the pruned ancestors' chunks of a version a prune compacted, the files a resume before v0.52.0 stored rooted, and the files a direct upload before v0.52.0 stored, and the copies a resume kept of them, under the prefix collapsed; and those S3 denies CargoShip what it needs to judge them, the tags at another key of them or a listing of a root they are in, as S3 does where your s3:ListBucket doesn't reach, which with the flag read as not stored and as holding no manifest, unless another spelling of that root holds one. Check the manifests are genuine first, as a planted one can name any object of the bucket, and claim a compaction: with the flag you also vouch that nothing is storing to the prefix, or to it collapsed, as an upload still storing has saved no manifest in its root yet, so don't pass it while a fleet writer stores there. No flag tags an object in the root of an upload in another dataset's uploads/ tree, nested in the prefix, beside it, its parent's or rooted (/PREFIX/uploads/), nor one in a root that holds another upload's manifest
      --dry-run                 Report what would be tagged without changing any tags
  -h, --help                    help for tag-existing
      --json                    Print the report as JSON
      --region string           AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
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

