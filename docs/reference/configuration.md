# Configuration schema

CargoShip reads a few settings from a YAML configuration file, so you don't have
to repeat them on every command. Only the keys listed under
[Which keys are read](#which-keys-are-read) change what a command does; the rest of
the schema is accepted and validated, and has no effect. A command-line flag wins
over the file, and for the region and AWS profile so does the
[environment](/reference/environment-variables). See
[Config files & precedence](/guides/config/files).

```bash
cargoship config --generate > new.yaml # an annotated example; merge it into your file by hand
cargoship config --show                # print the loaded configuration
cargoship config --validate            # validate the active config and list unread keys
cargoship config --validate-detailed   # also check AWS connectivity & bucket access
```

::: warning Don't redirect `--generate` onto your config
`cargoship config --generate > ~/.cargoship.yaml` replaces the file, including any
`cost_control` notes, comments and keys you added. Write to a new file and copy
across what you need, or use `cargoship setup`, which merges and keeps a `.bak`.
:::

## File location

Config files are discovered by name (`.cargoship.yaml`) in this order:

1. `$HOME/.cargoship.yaml`
2. `$HOME/.config/cargoship/.cargoship.yaml`
3. `./.cargoship.yaml` (current directory)

The [interactive setup wizard](/guides/config/setup) (`cargoship setup`) writes
`~/.cargoship.yaml` for you. You can also point at any file with `--file`.

## Which keys are read

Only these keys change what a command does; a command-line flag wins over each:

| Key | What it does |
|-----|--------------|
| `aws.region` | The region when `--region`, `AWS_REGION`, `AWS_DEFAULT_REGION` and the profile's region give none (the environment beats the file). See [how the region is chosen](/start/aws-setup#region). |
| `aws.profile` | The AWS profile when a command's `--profile`, `AWS_PROFILE` and `AWS_DEFAULT_PROFILE` name none. |
| `storage.default_storage_class` | The default `--storage-class` of `upload` and `sync`. |
| `storage.kms_key_id` | The default `--kms-key-id` of `upload` and `sync`. |
| `security.require_encryption` | When `true`, `upload` and `sync` refuse to run without a KMS key (from `--kms-key-id` or `storage.kms_key_id`). |
| `storage.sse_encryption` | Only checked with `require_encryption`: `false` contradicts it, so the command refuses. |
| `magika.*` | [Magika file-type detection](/guides/features/magika). |

Every other key below is accepted and validated but has **no effect**. Each run
names a file's unread keys on stderr, and `cargoship config --validate` lists them
(it still exits 0). `cost_control` isn't read: budgets live in the budget store
(`cargoship budget set`).

## Schema

The file has eight top-level sections. Defaults below are the values
`config --show` reports when a key is omitted.

### `aws`

| Key | Type | Default | Notes |
|-----|------|---------|-------|
| `region` | string | — | **Read.** Used when `--region`, `AWS_REGION` / `AWS_DEFAULT_REGION` and the profile give no region; else the bucket's own. |
| `profile` | string | — | **Read.** Used when `--profile` and `AWS_PROFILE` name no profile. |
| `access_key_id` | string | — | Prefer the credential chain; avoid committing keys. |
| `secret_access_key` | string | — | |
| `session_token` | string | — | For temporary credentials. |
| `s3_endpoint` | string | — | S3-compatible endpoint override (Wasabi, B2, MinIO). |
| `use_path_style` | bool | `false` | Path-style S3 addressing (needed by some S3-compatible providers). |
| `max_retries` | int | `3` | SDK retry attempts. |
| `retry_max_delay` | duration | `30s` | Max backoff between retries. |
| `request_timeout` | duration | `5m` | Per-request timeout. |

### `storage`

| Key | Type | Default | Notes |
|-----|------|---------|-------|
| `default_bucket` | string | — | Used when a command omits the bucket. |
| `default_storage_class` | string | — | **Read.** Default `--storage-class` of `upload` and `sync`. |
| `kms_key_id` | string | — | **Read.** Default `--kms-key-id` of `upload`; `sync`'s SSE-KMS key. |
| `sse_encryption` | bool | `true` | Checked only with `security.require_encryption` (`false` contradicts it). S3 always encrypts new objects. |
| `object_tagging` | map | — | Tags applied to uploaded objects. |
| `metadata_directive` | string | `REPLACE` | S3 metadata directive. |

### `upload`

| Key | Type | Default | Notes |
|-----|------|---------|-------|
| `max_concurrency` | int | `8` | Parallel upload workers (1–100). |
| `chunk_size` | size | `16MB` | Target chunk size. |
| `enable_adaptive_sizing` | bool | `true` | Auto-tune chunk size to the workload. |
| `max_prefixes` | int | `8` | Upper bound on parallel S3 prefixes. |
| `prefix_pattern` | string | `hash` | Prefix distribution pattern. |
| `compression_type` | string | `zstd` | Archive compression algorithm. |
| `compression_level` | int | `3` | Zstandard level (1–22). |
| `checksum_algorithm` | string | `SHA256` | Integrity checksum. |
| `memory_limit` | size | — | Optional cap on pipeline memory. |

### `metrics`

| Key | Type | Default | Notes |
|-----|------|---------|-------|
| `enabled` | bool | `true` | Publish CloudWatch metrics. |
| `namespace` | string | `CargoShip/Production` | **Required when enabled.** |
| `flush_interval` | duration | `30s` | How often metrics are flushed. |
| `batch_size` | int | `20` | Metrics per batch. |
| `region` | string | — | Defaults to `aws.region`. |
| `dry_run` | bool | `false` | Compute but don't publish metrics. |

### `logging`

| Key | Type | Default | Notes |
|-----|------|---------|-------|
| `level` | string | `info` | One of `debug`, `info`, `warn`, `error`. |
| `structured` | bool | `false` | JSON structured logs. |
| `timestamp` | bool | `true` | Include timestamps. |
| `caller` | bool | `false` | Include caller file/line. |
| `output` | string | — | Log destination (default stderr). |

### `security`

| Key | Type | Default | Notes |
|-----|------|---------|-------|
| `require_encryption` | bool | `false` | **Read.** `upload` and `sync` refuse to run without a KMS key. |
| `allowed_regions` | list | — | Restrict which regions may be used. |
| `allowed_storage_classes` | list | all seven (below) | Restrict selectable classes. |
| `max_file_size` | size | — | Reject files larger than this. |
| `blocked_extensions` | list | — | Reject these file extensions. |

Valid storage classes: `STANDARD`, `STANDARD_IA`, `ONEZONE_IA`,
`INTELLIGENT_TIERING`, `GLACIER_IR`, `GLACIER`, `DEEP_ARCHIVE`.

### `cargohold`

Sharding settings ("CargoHold" is an old name for sharding) — see
[Multi-prefix sharding](/guides/features/sharding). None of these keys is read: set
`--shard-count`, `--shard-strategy` and `--compression-level` on the command
instead. The commands' own defaults are adaptive shards for `upload` (10 for
`sync`), `round-robin`, and content-aware compression.

| Key | Type | Default | Notes |
|-----|------|---------|-------|
| `enable` | bool | `true` | |
| `shard_count` | int | `10` | Shards (1–100). |
| `shard_strategy` | string | `hash` | One of `round-robin`, `hash`, `size`, `type`, `directory`. |
| `compression_level` | int | `3` | Zstandard level (1–22). |

### `magika`

AI file-type detection — see [Magika AI file detection](/guides/features/magika).

| Key | Type | Default | Notes |
|-----|------|---------|-------|
| `enabled` | bool | `false` | Opt-in; requires `pip install magika`. |
| `binary_path` | string | — | Auto-discovered on `PATH` if empty. |
| `batch_size` | int | `100` | Files per batch (1–10000). |
| `timeout` | duration | `30s` | Per-batch timeout. |
| `enable_cache` | bool | `true` | Cache detection results. |
| `use_mime_type` | bool | `false` | Report MIME type instead of content label. |
| `include_scores` | bool | `false` | Include confidence scores. |

## Validation

`cargoship config --validate` enforces: `storage.default_storage_class`, when set,
is one of the seven valid classes (`aws.region` is optional);
`upload.max_concurrency` is 1–100; `metrics.namespace` is set when metrics are
enabled; `logging.level` is one of debug/info/warn/error; `cargohold.shard_count`
is 1–100 and `shard_strategy` is one of round-robin/hash/size/type/directory;
`cargohold.compression_level` is 1–22; `magika.batch_size` is 1–10000 and
`magika.timeout` parses as a duration.

::: tip
`cargoship config --generate` prints every key CargoShip reads, commented out, so
you can start from a working file rather than build one by hand. Write it to a new
file; don't redirect it over an existing config.
:::

## See also

- [Config files & precedence](/guides/config/files)
- [Environment variables](/reference/environment-variables)
- [Interactive setup wizard](/guides/config/setup)
- Reference: [Configuration & context commands](/reference/commands/config)
