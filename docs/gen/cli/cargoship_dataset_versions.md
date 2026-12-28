## cargoship dataset versions

List the versions of one dataset, newest first

### Synopsis

List the versions of one dataset, newest first.

MANIFEST (manifest_encrypted and readable in --json) says whether each
version's manifest is plain or encrypted (--encrypt-manifest), which 'dataset
prune' refuses a dataset for. A manifest stored encrypted is marked encrypted,
and prune refuses it, even when its content doesn't record manifest
encryption: CargoShip records that in every manifest it encrypts, so another
writer stored that one. Only its own manifest names a version's dataset, so
without kms:Decrypt on the key of an encrypted one this command can't tell
which dataset it belongs to. It lists such a version, as "encrypted,
unreadable", only when its dataset is known without it: the dataset's first
version, whose upload ID is the dataset ID, or one a version it read builds
on. Its version, type, files, size and time are then unknown, and a warning on
stderr names it with its error. Another warning names each of the others under
the prefix. An encrypted manifest that can't be read for any other reason (a
throttle, a KMS error, or one that fails its binding to its upload, as a
manifest copied from another upload does) isn't listed: the warning for
unreadable manifests names it with its error.

```
cargoship dataset versions S3_URL --dataset-id ID [flags]
```

### Options

```
      --dataset-id string            Dataset ID to list versions of (from 'cargoship dataset list')
  -h, --help                         help for versions
      --json                         Output as JSON
  -r, --region string                AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
      --trust-manifest-key key-arn   Trust an encrypted manifest sealed under this KMS key (a key ARN or key ID, not an alias; repeatable, or a comma list) as its dataset's, as after a key rotation; without it, one sealed under another key than the version it builds on, or its data, is not trusted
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

