## cargoship ghostship init

Scaffold a deployable, write-only fleet-writer bundle (#613)

### Synopsis

Generate everything needed to deploy one ghostship writer against
s3://BUCKET/BASE: a strict write-only IAM policy, a config skeleton, a compose file
that wires credentials via a mounted file (not env), and the operator's config-signing
public key baked in.

This emits artifacts only — it does not call AWS. Attach the emitted policy to a new
IAM identity yourself (or use your own tooling), then fill in and sign the config. The
writer runs in signed config-over-S3 (pull) mode.

The emitted IAM policy is write-only and delete-free: PutObject and PutObjectTagging
(used only with tag_chunks) on the writer's own prefix, ListBucket scoped to it
and to its rooted twin (see 'ghostship iam-policy'), GetObject on its own
manifests only, read-only on its config,
GetEncryptionConfiguration on the bucket (its default encryption, which holds no
object data) and, with --kms-key-arn, kms:GenerateDataKey plus kms:Decrypt only
through S3 (SSE-KMS multipart uploads need it). A compromised writer can neither
read back, decrypt, nor delete any data; it can read its own manifests, so it diffs
against what S3 holds and sees when the version it builds on was deleted. A config
with no KMS key stores data under the bucket's default encryption, which a writer
that lost its manifest cache reads to show the default is a customer managed key.
--kms-key-arn also sets the config's s3_config.kms_key_id, so the agent stores data
and manifests SSE-KMS under that key.

The policy's ARNs are in the AWS partition of the --kms-key-arn, else of --region
(arn:aws-cn:s3:::... for cn-north-1, arn:aws-us-gov:s3:::... for us-gov-west-1), else
of the region the AWS SDK finds for --profile, else of us-east-1, which is in aws. A
--region and a --kms-key-arn in different partitions, and a --region not written in
lower case with no spaces, are usage errors; a --profile it can't load is an error.

Example:
  cargoship ghostship config-keygen --out ./keys
  cargoship ghostship init s3://backups/nas --writer-id lab-nas-1 \
    --kms-key-arn arn:aws:kms:us-west-2:123456789012:key/abcd \
    --public-key ./keys/config-signing-public.pem --out ./lab-nas-1

```
cargoship ghostship init S3_URL [flags]
```

### Options

```
  -h, --help                 help for init
      --image string         Container image to run in the emitted compose file (default "ghcr.io/scttfrdmn/cargoship:<this binary's version>")
      --kms-key-arn string   Fleet KMS key ARN (arn:aws:kms:REGION:ACCOUNT:key/KEY-ID, not an alias): the config's s3_config.kms_key_id, and kms:GenerateDataKey plus kms:Decrypt only through S3, scoped to that key
      --mint                 Provision the IAM identity live (create user + write-only policy + access key) and write credentials into the bundle; requires iam:Create* and iam:GetUser on the caller
      --out string           Directory to write the bundle into (default ./<writer-id>)
      --profile string       AWS profile to use for --mint, and whose region gives the policy's partition when --region and --kms-key-arn are unset (not CPU profiling, which is --cpu-profile)
      --public-key string    Path to the config-signing public key (from 'ghostship config-keygen') to bake into the bundle (required)
  -r, --region string        AWS region for the emitted compose file and --mint calls, and whose partition the policy's ARNs are in (default: the agent uses AWS_REGION, else the bucket's region; the policy's partition is the --kms-key-arn's, else that of AWS_REGION, the profile or the config file's aws.region, else of us-east-1, which is in aws)
      --writer-id string     Writer identity for this bundle (writers/<id>/). 'auto' derives a stable per-host id. Default: CARGOSHIP_WRITER_ID; an empty --writer-id with it set is refused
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

