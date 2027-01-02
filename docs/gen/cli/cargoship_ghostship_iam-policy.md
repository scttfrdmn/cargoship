## cargoship ghostship iam-policy

Emit a least-privilege, delete-free IAM policy for a fleet writer

### Synopsis

Emit the least-privilege AWS IAM policy for one ghostship writer of the fleet at
s3://BUCKET/PREFIX. Attach the emitted policy to the IAM user or role that your
writer runs as — a ghostship agent, or a cron'd 'cargoship sync --writer-id'.

Where the writer's data goes depends on how it runs:
  ghostship run --config-url s3://BUCKET/PREFIX  data at s3://BUCKET/writers/&lt;id&gt;/ (the default here,
                                                and what 'ghostship init' emits; --write-only is
                                                byte-for-byte init's policy)
  cargoship sync / ghostship run SOURCE S3_URL   data at s3://BUCKET/PREFIX/writers/&lt;id&gt;/
                                                (pass --data-under-base)
Either way the signed config is read from PREFIX/fleet/&lt;id&gt;/.

The policy grants only what a writer needs: PutObject/PutObjectTagging/GetObject/
AbortMultipartUpload scoped to writers/&lt;id&gt;/, plus ListBucket gated to that prefix
and to its rooted twin, /writers/&lt;id&gt;/ (since v0.58.0), where a release before
v0.58.0 may have stored the writer's uploads, which an agent lists one key of to
refuse such an upload rather than take it for absent (a listing alone, in a
statement of its own, WriterListPreFloorTrees; a policy made before v0.58.0
lacks it, and its writer warns every cycle, naming that statement, to add to the
writer's policy with nothing else in it changed), and to the uploads/ trees under
the other spellings of that prefix, such as writers//&lt;id&gt;/uploads/ (since v0.58.0,
a listing alone, WriterListOtherSpellings), which an agent lists one key of the
new version's root in to check that its ID is unused, and
GetEncryptionConfiguration on the bucket, which reads its default encryption
and no object data (PutObjectTagging is used only when the writer opts in to
lifecycle chunk tags with tag_chunks / --tag-chunks). It is deliberately delete-free and cannot reach
another writer's data: a compromised writer can't delete anything, but PutObject
lets it overwrite its own objects, chunks and manifests included. Only S3
Versioning or Object Lock on the bucket keeps the overwritten bytes (audit with
'cargoship fleet lock-status'). With --write-only, GetObject is only on the
writer's own manifests, by exact name: writers/&lt;id&gt;/uploads/*/NAME for
manifest.json.gz, manifest.json, manifest.encrypted.json.gz,
manifest.encrypted.json, manifest.partial.json.gz and
manifest.partial.encrypted.json.gz. It is denied on a direct upload's files
(uploads/*/files/*), so the only data still readable is a file of a
direct upload in the layout before v0.44.0 (uploads/&lt;id&gt;/&lt;path&gt;) whose name is
exactly one of those six. An agent reads back a manifest whose PUT response
was lost, and lists its own prefix to see that the version it builds on is
still stored. To give an existing writer this policy, put it in place of the one
attached to its IAM identity (for a minted writer, a new default version of
the managed policy 'ghostship init --mint' created). With --kms-key-arn it
also grants kms:GenerateDataKey and kms:Decrypt on that one key (AWS requires both to
multipart-upload SSE-KMS objects).

The policy's ARNs are in the AWS partition of the --kms-key-arn, else of --region
(arn:aws-cn:s3:::... for cn-north-1, arn:aws-us-gov:s3:::... for us-gov-west-1), else
of the region the AWS SDK finds, else of us-east-1, which is in aws. A --region and a
--kms-key-arn in different partitions, and a --region not written in lower case with
no spaces, are usage errors; a profile it can't load is an error.

Examples:
  cargoship ghostship iam-policy s3://my-bucket/backups --writer-id lab-nas-1
  cargoship ghostship iam-policy s3://my-bucket/backups --writer-id auto \
    --kms-key-arn arn:aws:kms:us-west-2:123456789012:key/abcd-1234 -o policy.json

```
cargoship ghostship iam-policy S3_URL [flags]
```

### Options

```
      --data-under-base      Scope data to PREFIX/writers/<id>/, where 'cargoship sync --writer-id' and 'ghostship run SOURCE_DIR S3_URL' write, instead of the bucket-root writers/<id>/ a --config-url agent writes to
  -h, --help                 help for iam-policy
      --kms-key-arn string   KMS key ARN for encrypted uploads (arn:aws:kms:REGION:ACCOUNT:key/KEY-ID, not an alias); adds kms:GenerateDataKey and kms:Decrypt (only through S3 with --write-only) scoped to that key
  -o, --output string        Write the policy JSON to this file instead of stdout
  -r, --region string        AWS region of the bucket, whose partition the policy's ARNs are in (arn:aws-cn:… for cn-*, arn:aws-us-gov:… for us-gov-*) (default: the --kms-key-arn's partition, else that of AWS_REGION, the profile or the config file's aws.region, else of us-east-1, which is in aws)
      --write-only           Emit the strict write-only policy: only PutObject and PutObjectTagging on data, GetObject only on its own manifests, and kms:Decrypt only through S3
      --writer-id string     Writer identity to scope the policy to (writers/<id>/). 'auto' derives a stable per-host id; empty scopes to the base prefix. Default: CARGOSHIP_WRITER_ID, else empty; an empty --writer-id with it set is refused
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

